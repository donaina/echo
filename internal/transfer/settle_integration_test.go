//go:build integration

package transfer_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/donaina/echo/internal/platform/caller"
	apperr "github.com/donaina/echo/internal/platform/errors"
	"github.com/donaina/echo/internal/transfer"
	"github.com/donaina/echo/internal/transfer/rail"
)

func settler(name string) caller.Identity {
	return caller.Identity{Subject: name, Scopes: []string{transfer.SettleScope}}
}

func refusedWith(t *testing.T, err error, code apperr.Code) {
	t.Helper()
	var typed *apperr.Error
	if !errors.As(err, &typed) || typed.Code != code {
		t.Errorf("error = %v, want %s", err, code)
	}
}

type settleRig struct {
	*railRig
	svc  *transfer.Service
	saga transfer.Saga
}

// newSettleRig has a transfer of 2000 the switch cannot explain, sent in a
// session that closed yesterday.
func newSettleRig(t *testing.T) *settleRig {
	r := newRailRig(t)
	s := r.create(t, "alice", 2_000)
	r.sim.Script(s.ID, rail.Unknown)
	r.driveTo(t, s.ID, transfer.StateResolving)
	rig := &settleRig{railRig: r, svc: transfer.NewService(r.store, r.dest, nil), saga: s}
	rig.exec(t, `UPDATE rail_sessions SET business_date = business_date - 1, cutoff_at = cutoff_at - interval '1 day'`)
	rig.exec(t, `UPDATE transfer_sagas SET created_at = created_at - interval '1 day'`)
	return rig
}

func (r *settleRig) exec(t *testing.T, sql string) {
	t.Helper()
	if _, err := r.pool.Exec(context.Background(), sql); err != nil {
		t.Fatal(err)
	}
}

func (r *settleRig) count(t *testing.T, sql string) (n int) {
	t.Helper()
	if err := r.pool.QueryRow(context.Background(), sql).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func (r *settleRig) try(outcome string) (transfer.Proposal, error) {
	return r.svc.ProposeSettlement(context.Background(), settler("ops-a"), transfer.ProposeCommand{
		TransferID: r.saga.ID, Outcome: outcome, Reason: "the bank answered", Evidence: "bank ref 991",
	})
}

func (r *settleRig) propose(t *testing.T, outcome string) transfer.Proposal {
	t.Helper()
	p, err := r.try(outcome)
	if err != nil {
		t.Fatalf("propose: %v", err)
	}
	return p
}

func (r *settleRig) approve(p transfer.Proposal, by string) (transfer.Proposal, error) {
	return r.svc.ApproveSettlement(context.Background(), settler(by), p.ID, "checked the report")
}

func (r *settleRig) due(t *testing.T) {
	r.exec(t, `UPDATE transfer_sagas SET next_attempt_at = now()`)
}

// TestTwoOperatorsSettleAnUnknownTransfer: the saga acts on their answer as it
// would on the switch's, and the day's settlement counts it.
func TestTwoOperatorsSettleAnUnknownTransfer(t *testing.T) {
	for outcome, want := range map[string]struct {
		state           string
		balance, settle int64
	}{
		transfer.OutcomeApplied: {transfer.StateCompleted, 8_000, 2_000},
		transfer.OutcomeRefused: {transfer.StateFailed, 10_000, 0},
	} {
		t.Run(outcome, func(t *testing.T) {
			r := newSettleRig(t)
			p := r.propose(t, outcome)
			if got, _ := r.store.Get(context.Background(), r.saga.ID); got.State != transfer.StateResolving {
				t.Fatalf("a proposal alone moved the saga to %s", got.State)
			}
			got, err := r.approve(p, "ops-b")
			if err != nil || got.Status != transfer.ProposalApproved {
				t.Fatalf("approve = %+v, %v", got, err)
			}
			r.driveTo(t, r.saga.ID, want.state)
			r.money(t, want.balance, 0)

			yesterday := time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -1)
			cycle, err := r.store.SettleCycle(context.Background(), yesterday, "NGN")
			if err != nil || cycle.OutboundMinor != want.settle {
				t.Errorf("settled outbound = %d, %v; want %d", cycle.OutboundMinor, err, want.settle)
			}
			if outcome == transfer.OutcomeApplied && !r.wallet.holds[r.saga.ID].valueDate.Equal(yesterday) {
				t.Errorf("debited on %s, want the session's date", r.wallet.holds[r.saga.ID].valueDate)
			}
			if n := r.count(t, `SELECT count(DISTINCT actor) FROM audit_log WHERE action LIKE 'transfer.settleUnknown.%'
				AND detail->>'reason' <> '' AND detail->>'evidence' = 'bank ref 991'`); n != 2 {
				t.Errorf("%d operators in the audit log, want 2", n)
			}
			_, err = r.approve(p, "ops-c")
			refusedWith(t, err, apperr.Conflict)
		})
	}
}

// TestSettlementTakesTwoPeople, neither of them the customer.
func TestSettlementTakesTwoPeople(t *testing.T) {
	r := newSettleRig(t)
	p := r.propose(t, transfer.OutcomeApplied)
	_, err := r.approve(p, "ops-a")
	refusedWith(t, err, apperr.Forbidden)
	_, err = r.approve(p, r.saga.CreatedBy)
	refusedWith(t, err, apperr.Forbidden)
	_, err = r.svc.ApproveSettlement(context.Background(), operator(), p.ID, "command:execute is not enough")
	refusedWith(t, err, apperr.Forbidden)
	if _, err := r.pool.Exec(context.Background(),
		`UPDATE settlement_proposals SET status = 'approved', approved_by = proposed_by`); err == nil {
		t.Error("the database let one person propose and approve")
	}
	if got, _ := r.store.Get(context.Background(), r.saga.ID); got.State != transfer.StateResolving {
		t.Errorf("state = %s after refused approvals", got.State)
	}

	// Replacing a proposal does not carry its author's place over: an
	// approval is of the proposal that was read.
	newer, err := r.svc.ProposeSettlement(context.Background(), settler("ops-b"), transfer.ProposeCommand{
		TransferID: r.saga.ID, Outcome: transfer.OutcomeRefused, Reason: "no", Evidence: "report"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = r.approve(p, "ops-c")
	refusedWith(t, err, apperr.Conflict)
	_, err = r.approve(newer, "ops-b")
	refusedWith(t, err, apperr.Forbidden)
}

// TestRefusalWaitsForTheSessionToEnd: until then the switch may still pay.
func TestRefusalWaitsForTheSessionToEnd(t *testing.T) {
	r := newSettleRig(t)
	p := r.propose(t, transfer.OutcomeRefused)
	r.exec(t, `UPDATE rail_sessions SET business_date = business_date + 1, cutoff_at = cutoff_at + interval '1 day'`)
	_, err := r.try(transfer.OutcomeRefused)
	refusedWith(t, err, apperr.SettlementCycleOpen)
	_, err = r.approve(p, "ops-b")
	refusedWith(t, err, apperr.SettlementCycleOpen)
	r.money(t, 10_000, 2_000)
	if _, err := r.try(transfer.OutcomeApplied); err != nil {
		t.Errorf("a payment the bank confirms need not wait: %v", err)
	}
}

// TestTheSwitchsOwnAnswerWins: it is asked again at approval, and its answer
// is followed even when both operators said otherwise.
func TestTheSwitchsOwnAnswerWins(t *testing.T) {
	r := newSettleRig(t)
	p := r.propose(t, transfer.OutcomeRefused)
	r.sim.OnQuery(r.saga.ID, rail.Applied)
	got, err := r.approve(p, "ops-b")
	if err != nil || got.Status != transfer.ProposalOvertaken {
		t.Fatalf("approve = %+v, %v; want overtaken", got, err)
	}
	r.due(t)
	r.driveTo(t, r.saga.ID, transfer.StateCompleted)
	r.money(t, 8_000, 0)
	_, err = r.try(transfer.OutcomeRefused)
	refusedWith(t, err, apperr.Conflict)
}

// unreachable is a destination whose enquiry never gets through.
type unreachable struct{ transfer.Destination }

func (unreachable) Enquiry(context.Context, string) (transfer.CreditResult, error) {
	return transfer.CreditResult{}, errors.New("connection refused")
}

// TestAnUnreachableSwitchHasNotBeenAsked, so nothing is settled.
func TestAnUnreachableSwitchHasNotBeenAsked(t *testing.T) {
	r := newSettleRig(t)
	p := r.propose(t, transfer.OutcomeRefused)
	svc := transfer.NewService(r.store, unreachable{r.dest}, nil)
	_, err := svc.ApproveSettlement(context.Background(), settler("ops-b"), p.ID, "ok")
	refusedWith(t, err, apperr.DependencyUnavailable)
	if got, _ := r.store.Proposal(context.Background(), p.ID); got.Status != transfer.ProposalOpen {
		t.Errorf("proposal = %s, want it still open", got.Status)
	}
	r.money(t, 10_000, 2_000)
}

// TestLateUnknownDoesNotEraseTheAnswer: the worker's status query was in
// flight when the operators settled, and came back with nothing.
func TestLateUnknownDoesNotEraseTheAnswer(t *testing.T) {
	r := newSettleRig(t)
	ctx := context.Background()
	if _, err := r.approve(r.propose(t, transfer.OutcomeApplied), "ops-b"); err != nil {
		t.Fatal(err)
	}
	ins, err := r.store.OutboundInstruction(ctx, r.saga.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.store.UpdateInstruction(ctx, ins.ID, "unknown", "", "", ""); err != nil {
		t.Fatal(err)
	}
	if ins, _ = r.store.OutboundInstruction(ctx, r.saga.ID); ins.Status != "applied" {
		t.Errorf("instruction = %s, want applied", ins.Status)
	}
}

// TestSettlingATransferNobodyRecorded: parked before instructions were written
// ahead of the send, and debited first as sagas then were. The operators name
// the session, and the instruction is written with their answer.
func TestSettlingATransferNobodyRecorded(t *testing.T) {
	for outcome, balance := range map[string]int64{transfer.OutcomeApplied: 8_000, transfer.OutcomeRefused: 10_000} {
		t.Run(outcome, func(t *testing.T) {
			r := newSettleRig(t)
			ctx := context.Background()
			ins, err := r.store.OutboundInstruction(ctx, r.saga.ID)
			if err != nil {
				t.Fatal(err)
			}
			tx, err := r.wallet.Capture(ctx, r.saga.ID, "rail", time.Time{})
			if err != nil {
				t.Fatal(err)
			}
			r.exec(t, `DELETE FROM rail_instructions`)
			r.exec(t, `UPDATE transfer_sagas SET capture_tx_id = '`+tx+`'`)
			old := time.Now().UTC().AddDate(0, 0, -30)
			if _, err := r.store.EnsureSession(ctx, "nip-old", old, old, old); err != nil {
				t.Fatal(err)
			}

			cmd := transfer.ProposeCommand{TransferID: r.saga.ID, Outcome: outcome, Reason: "found it", Evidence: "report 12"}
			for _, session := range []string{"", "nip-nowhere", "nip-old"} {
				cmd.SessionID = session
				_, err := r.svc.ProposeSettlement(ctx, settler("ops-a"), cmd)
				refusedWith(t, err, apperr.ValidationFailed)
			}
			cmd.SessionID = ins.SessionID
			p, err := r.svc.ProposeSettlement(ctx, settler("ops-a"), cmd)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := r.approve(p, "ops-b"); err != nil {
				t.Fatal(err)
			}
			r.due(t)
			r.drive(t, r.saga.ID)
			r.money(t, balance, 0)
			if got, err := r.store.OutboundInstruction(ctx, r.saga.ID); err != nil || got.SessionID != ins.SessionID || r.sim.transfers != 1 {
				t.Errorf("instruction = %+v, %v after %d sends", got, err, r.sim.transfers)
			}
		})
	}
}

// TestSettlementWithoutItsAuditDidNotHappen, at either step.
func TestSettlementWithoutItsAuditDidNotHappen(t *testing.T) {
	r := newSettleRig(t)
	p := r.propose(t, transfer.OutcomeApplied)
	r.exec(t, `ALTER TABLE audit_log ADD CONSTRAINT refuse_audit CHECK (false) NOT VALID`)
	if _, err := r.approve(p, "ops-b"); err == nil {
		t.Error("approved without an audit row")
	}
	if _, err := r.try(transfer.OutcomeRefused); err == nil {
		t.Error("proposed without an audit row")
	}
	if got, _ := r.store.Get(context.Background(), r.saga.ID); got.State != transfer.StateResolving {
		t.Errorf("state = %s", got.State)
	}
	if n := r.count(t, `SELECT count(*) FROM settlement_proposals WHERE status = 'open'`); n != 1 {
		t.Errorf("%d open proposals, want the first", n)
	}
}

func TestHTTPSettleUnknown(t *testing.T) {
	srv, f := setupHTTP(t)
	ctx := context.Background()
	f.wallet.fund("alice", 1_000)
	s := f.create(t, "alice", 250)
	day := time.Now().UTC().Truncate(24 * time.Hour)
	if _, err := f.store.EnsureSession(ctx, "nip-today", day, day, day.AddDate(0, 0, 1)); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.Advance(ctx, s.ID, transfer.StateReceived, transfer.StateResolving, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	as := func(id caller.Identity) func(*http.Request) {
		return func(r *http.Request) {
			if err := gwSigner.SetHeaders(r, id); err != nil {
				t.Fatal(err)
			}
		}
	}
	const path = "/commands/transfer/settle-unknown"
	body := `{"transfer_id":"` + s.ID + `","session_id":"nip-today","outcome":"applied","reason":"r","evidence":"e"}`

	if status, raw := callTransfer(t, srv, http.MethodPost, path, body, ulid.Make().String()); status != http.StatusForbidden {
		t.Fatalf("a customer proposing = %d: %s", status, raw)
	}
	key := ulid.Make().String()
	var first struct{ ID, Status string }
	for range 2 { // the same command twice is one proposal
		status, raw := callTransfer(t, srv, http.MethodPost, path, body, key, as(settler("ops-a")))
		if status != http.StatusCreated {
			t.Fatalf("propose = %d: %s", status, raw)
		}
		before := first.ID
		if err := json.Unmarshal(raw, &first); err != nil || before != "" && first.ID != before {
			t.Fatalf("replay = %s (%v), want proposal %s", raw, err, before)
		}
	}
	if status, raw := callTransfer(t, srv, http.MethodGet, path+"/"+first.ID, "", "", as(settler("ops-b"))); status != http.StatusOK {
		t.Fatalf("read = %d: %s", status, raw)
	}
	status, raw := callTransfer(t, srv, http.MethodPost, path+"/"+first.ID+"/approve", `{"reason":"checked"}`,
		ulid.Make().String(), as(settler("ops-b")))
	if err := json.Unmarshal(raw, &first); status != http.StatusOK || err != nil || first.Status != "approved" {
		t.Fatalf("approve = %d: %s", status, raw)
	}
}
