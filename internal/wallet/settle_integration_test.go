//go:build integration

package wallet_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/donaina/echo/internal/ledger"
	"github.com/donaina/echo/internal/platform/caller"
	apperr "github.com/donaina/echo/internal/platform/errors"
	"github.com/donaina/echo/internal/wallet"
	"github.com/donaina/echo/internal/wallet/posting"
)

func settler(subject string) wallet.Actor {
	return wallet.Actor{Service: "gateway", Subject: subject, Scopes: []string{wallet.SettleScope}}
}

func refusedWith(t *testing.T, err error, code apperr.Code) {
	t.Helper()
	var typed *apperr.Error
	if !errors.As(err, &typed) || typed.Code != code {
		t.Fatalf("error = %v, want %s", err, code)
	}
}

// refusal is a wallet frozen because the core refused one of its movements.
type refusal struct {
	*wallet.Store
	pool  *pgxpool.Pool
	svc   *wallet.Service
	core  *posting.Mock
	alice ledger.Account
	tx    ledger.Transaction
	ref   string
}

func refuse(t *testing.T, s *wallet.Store, pool *pgxpool.Pool, alice ledger.Account, tx ledger.Transaction) *refusal {
	t.Helper()
	r := &refusal{Store: s, pool: pool, core: posting.NewMock(), alice: alice, tx: tx}
	r.svc = wallet.NewService(s).WithCore(r.core)
	r.ref = r.refused(t, tx)
	return r
}

// refused has the core refuse the posting of tx, now and when asked again.
func (r *refusal) refused(t *testing.T, tx ledger.Transaction) string {
	t.Helper()
	ref := postingFor(t, r.Store, tx.ID).ReferenceNumber
	r.core.Script(ref, posting.Rejected)
	r.core.OnEnquiry(ref, posting.Rejected)
	work(t, newWorker(t, r.Store, r.core))
	r.is(t, tx, "rejected", "frozen")
	return ref
}

func (r *refusal) is(t *testing.T, tx ledger.Transaction, status, account string) {
	t.Helper()
	acc, err := r.Account(context.Background(), r.alice.ID)
	if err != nil {
		t.Fatal(err)
	}
	if p := postingFor(t, r.Store, tx.ID); p.Status != status || string(acc.Status) != account {
		t.Fatalf("posting %s, account %s; want %s and %s", p.Status, acc.Status, status, account)
	}
}

func (r *refusal) settle(by, ref, outcome string) (wallet.RefusedSettlement, error) {
	return r.svc.SettleRefused(context.Background(), settler(by), wallet.SettleRefusedCommand{
		Reference: ref, Outcome: outcome, Reason: "the core answered", Evidence: "ticket 17",
	})
}

func (r *refusal) approve(by, id string) (wallet.RefusedSettlement, error) {
	return r.svc.ApproveRefused(context.Background(), settler(by), id, "checked", "corr")
}

func (r *refusal) propose(t *testing.T) wallet.RefusedSettlement {
	t.Helper()
	p, err := r.settle("ops-a", r.ref, wallet.OutcomeReverse)
	if err != nil || p.Status != wallet.SettlementOpen {
		t.Fatalf("propose = %+v, %v", p, err)
	}
	return p
}

func refusedFunding(t *testing.T) *refusal {
	s, pool, alice, tx := mappedFunding(t)
	return refuse(t, s, pool, alice, tx)
}

// TestBookedReopensOnlyOnTheCoresWord, however sure the operator is.
func TestBookedReopensOnlyOnTheCoresWord(t *testing.T) {
	r := refusedFunding(t)
	_, err := r.settle("ops-a", r.ref, wallet.OutcomeBooked)
	refusedWith(t, err, apperr.Conflict)
	r.core.OnEnquiry(r.ref, posting.Unknown)
	_, err = r.settle("ops-a", r.ref, wallet.OutcomeBooked)
	refusedWith(t, err, apperr.DependencyUnavailable)
	r.is(t, r.tx, "rejected", "frozen")

	r.core.OnEnquiry(r.ref, posting.Posted)
	got, err := r.settle("ops-a", r.ref, wallet.OutcomeBooked)
	if err != nil || got.Status != wallet.SettlementSettled || got.AccountStatus != "active" {
		t.Fatalf("settle = %+v, %v", got, err)
	}
	r.is(t, r.tx, "resolved-posted", "active")
	if p := postingFor(t, r.Store, r.tx.ID); p.CoreRef == nil || *p.CoreRef != "core-"+r.ref {
		t.Errorf("core reference = %v", p.CoreRef)
	}
	if got := availableOf(t, r.Store, r.alice.ID); got != 1_000 {
		t.Errorf("available = %d, want 1000: nothing moved", got)
	}
	if n := count(t, r.pool, `SELECT count(*) FROM audit_log WHERE action = 'posting.settleRefused'
		AND actor = 'ops-a' AND detail->>'reason' <> '' AND detail->>'evidence' = 'ticket 17'`); n != 1 {
		t.Errorf("audit rows = %d, want 1", n)
	}
	_, err = r.settle("ops-a", r.ref, wallet.OutcomeBooked)
	refusedWith(t, err, apperr.Conflict)
}

// TestTwoOperatorsReverseARefusedMovement: the customer's money goes back to
// what it was, and the core is told nothing.
func TestTwoOperatorsReverseARefusedMovement(t *testing.T) {
	for name, c := range map[string]struct{ withdrawn, before, after int64 }{
		"funding": {0, 1_000, 0}, "withdrawal": {300, 700, 1_000},
	} {
		t.Run(name, func(t *testing.T) {
			s, pool, alice, tx := mappedFunding(t)
			if c.withdrawn > 0 {
				work(t, newWorker(t, s, posting.NewMock()))
				var err error
				if tx, err = s.Withdraw(context.Background(), asOwner(alice), alice.ID,
					ledger.AmountMinor(c.withdrawn), "NGN", "", "ref", "corr"); err != nil {
					t.Fatal(err)
				}
			}
			r := refuse(t, s, pool, alice, tx)
			p := r.propose(t)
			r.is(t, tx, "rejected", "frozen")
			if got := availableOf(t, s, alice.ID); got != c.before {
				t.Fatalf("a proposal alone moved money: available %d, want %d", got, c.before)
			}
			_, err := r.approve("ops-a", p.ID)
			refusedWith(t, err, apperr.Forbidden)

			got, err := r.approve("ops-b", p.ID)
			if err != nil || got.Status != wallet.SettlementSettled || got.ReversalID == nil {
				t.Fatalf("approve = %+v, %v", got, err)
			}
			r.is(t, tx, "canceled", "active")
			if got := availableOf(t, s, alice.ID); got != c.after {
				t.Errorf("available = %d, want %d", got, c.after)
			}
			if n := count(t, pool, `SELECT count(*) FROM postings WHERE reverses_reference IS NOT NULL`); n != 0 {
				t.Errorf("%d reversals for the core, want none: it never booked the original", n)
			}
			if n := count(t, pool, `SELECT count(DISTINCT actor) FROM audit_log
				WHERE action LIKE 'posting.settleRefused.%' AND detail->>'reason' <> ''`); n != 2 {
				t.Errorf("%d operators in the audit log, want 2", n)
			}
			_, err = r.approve("ops-c", p.ID)
			refusedWith(t, err, apperr.Conflict)
		})
	}
}

// TestTheCoreOvertakesAReversal it has booked since it was proposed.
func TestTheCoreOvertakesAReversal(t *testing.T) {
	r := refusedFunding(t)
	p := r.propose(t)
	r.core.OnEnquiry(r.ref, posting.Unknown)
	_, err := r.approve("ops-b", p.ID)
	refusedWith(t, err, apperr.DependencyUnavailable)
	r.is(t, r.tx, "rejected", "frozen")

	r.core.OnEnquiry(r.ref, posting.Posted)
	got, err := r.approve("ops-b", p.ID)
	if err != nil || got.Status != wallet.SettlementOvertaken || got.ReversalID != nil {
		t.Fatalf("approve = %+v, %v", got, err)
	}
	r.is(t, r.tx, "resolved-posted", "active")
	if got := availableOf(t, r.Store, r.alice.ID); got != 1_000 {
		t.Errorf("available = %d, want 1000: nothing reversed", got)
	}
}

// TestAccountStaysFrozenWhileARefusalIsLeft.
func TestAccountStaysFrozenWhileARefusalIsLeft(t *testing.T) {
	r := refusedFunding(t)
	second, err := r.Fund(context.Background(), operator(), r.alice.ID, 500, "NGN", "", "ref", "corr")
	if err != nil {
		t.Fatal(err)
	}
	other := r.refused(t, second)
	r.core.OnEnquiry(r.ref, posting.Posted)
	r.core.OnEnquiry(other, posting.Posted)
	if got, err := r.settle("ops-a", r.ref, wallet.OutcomeBooked); err != nil || got.AccountStatus != "frozen" {
		t.Fatalf("settle the first = %+v, %v; want still frozen", got, err)
	}
	if got, err := r.settle("ops-a", other, wallet.OutcomeBooked); err != nil || got.AccountStatus != "active" {
		t.Fatalf("settle the last = %+v, %v; want active", got, err)
	}
}

// TestReversalLimits: money the switch moved, and money the customer no longer
// has, are not reversed.
func TestReversalLimits(t *testing.T) {
	t.Run("rail", func(t *testing.T) {
		s, pool, alice, tx := capturedTransfer(t)
		r := refuse(t, s, pool, alice, tx)
		_, err := r.settle("ops-a", r.ref, wallet.OutcomeReverse)
		refusedWith(t, err, apperr.ValidationFailed)
		r.core.OnEnquiry(r.ref, posting.Posted)
		if _, err := r.settle("ops-a", r.ref, wallet.OutcomeBooked); err != nil {
			t.Fatal(err)
		}
		r.is(t, tx, "resolved-posted", "active")
	})
	t.Run("spent", func(t *testing.T) {
		s, pool, alice, tx := mappedFunding(t)
		bob := openAccount(t, s, ledger.AccountWallet, strPtr("user-bob"))
		if _, err := s.InternalTransfer(context.Background(), asOwner(alice), alice.ID, bob.ID, 1, "NGN", "", "corr"); err != nil {
			t.Fatal(err)
		}
		r := refuse(t, s, pool, alice, tx)
		p := r.propose(t)
		_, err := r.approve("ops-b", p.ID)
		refusedWith(t, err, apperr.InsufficientFunds)
		r.is(t, tx, "rejected", "frozen")
		if got := availableOf(t, s, alice.ID); got != 999 {
			t.Errorf("available = %d, want 999", got)
		}
	})
}

// TestWhoMaySettle: not the customer, and not without the scope.
func TestWhoMaySettle(t *testing.T) {
	r := refusedFunding(t)
	p := r.propose(t)
	r.core.OnEnquiry(r.ref, posting.Posted)
	for _, outcome := range []string{wallet.OutcomeBooked, wallet.OutcomeReverse} {
		_, err := r.settle(*r.alice.OwnerRef, r.ref, outcome)
		refusedWith(t, err, apperr.Forbidden)
	}
	_, err := r.approve(*r.alice.OwnerRef, p.ID)
	refusedWith(t, err, apperr.Forbidden)
	_, err = r.svc.ApproveRefused(context.Background(), backOffice(), p.ID, "command:execute is not enough", "corr")
	refusedWith(t, err, apperr.Forbidden)
	_, err = r.svc.SettleRefused(context.Background(), backOffice(), wallet.SettleRefusedCommand{
		Reference: r.ref, Outcome: wallet.OutcomeBooked, Reason: "r", Evidence: "e"})
	refusedWith(t, err, apperr.Forbidden)
	r.is(t, r.tx, "rejected", "frozen")
}

// TestANewerProposalReplacesAnOpenOne, so approval is of what was read.
func TestANewerProposalReplacesAnOpenOne(t *testing.T) {
	r := refusedFunding(t)
	old := r.propose(t)
	r.propose(t)
	_, err := r.approve("ops-b", old.ID)
	refusedWith(t, err, apperr.Conflict)
	r.is(t, r.tx, "rejected", "frozen")
}

// TestApprovalsAtOnceReverseOnce.
func TestApprovalsAtOnceReverseOnce(t *testing.T) {
	r := refusedFunding(t)
	p := r.propose(t)
	var wg sync.WaitGroup
	errs := make([]error, 4)
	for i, by := range []string{"ops-b", "ops-c", "ops-d", "ops-e"} {
		wg.Go(func() { _, errs[i] = r.approve(by, p.ID) })
	}
	wg.Wait()
	won := 0
	for _, err := range errs {
		if err == nil {
			won++
			continue
		}
		refusedWith(t, err, apperr.Conflict)
	}
	if n := count(t, r.pool, `SELECT count(*) FROM transactions WHERE reverses_id IS NOT NULL`); won != 1 || n != 1 {
		t.Errorf("%d approvals won and %d reversals written, want 1 and 1", won, n)
	}
	r.is(t, r.tx, "canceled", "active")
}

// TestSettlingWithoutItsAuditDoesNotHappen.
func TestSettlingWithoutItsAuditDoesNotHappen(t *testing.T) {
	r := refusedFunding(t)
	p := r.propose(t)
	allow := refuseAudit(t, r.pool)
	if _, err := r.approve("ops-b", p.ID); err == nil {
		t.Error("reversed without an audit row")
	}
	r.core.OnEnquiry(r.ref, posting.Posted)
	if _, err := r.settle("ops-a", r.ref, wallet.OutcomeBooked); err == nil {
		t.Error("settled without an audit row")
	}
	allow()
	r.is(t, r.tx, "rejected", "frozen")
	if got := availableOf(t, r.Store, r.alice.ID); got != 1_000 {
		t.Errorf("available = %d, want 1000", got)
	}
}

// TestAClosedAccountIsNotFrozen, or settling would reopen it.
func TestAClosedAccountIsNotFrozen(t *testing.T) {
	s, pool, alice, tx := mappedFunding(t)
	exec(t, pool, `UPDATE accounts SET status = 'closed' WHERE account_type = 'wallet'`)
	core := posting.NewMock()
	core.Script(postingFor(t, s, tx.ID).ReferenceNumber, posting.Rejected)
	work(t, newWorker(t, s, core))
	(&refusal{Store: s, alice: alice}).is(t, tx, "rejected", "closed")
}

// TestHTTPSettleRefused: a repeated command id answers as it did the first
// time, and nothing is reversed twice.
func TestHTTPSettleRefused(t *testing.T) {
	r := refusedFunding(t)
	srv := serve(t, r.svc, r.pool)
	send := func(method, path, body, subject, key string) (int, string, map[string]any) {
		t.Helper()
		id := caller.Identity{Subject: subject, Scopes: []string{wallet.SettleScope}}
		if subject == *r.alice.OwnerRef {
			id = customer(subject)
		}
		status, _, raw := callAs(t, srv, method, path, body, gwSigner, id,
			func(req *http.Request) { req.Header.Set("Idempotency-Key", key) })
		var fields map[string]any
		if err := json.Unmarshal(raw, &fields); err != nil {
			t.Fatalf("%s: %v", raw, err)
		}
		return status, string(raw), fields
	}
	const path = "/commands/posting/settle-refused"
	body := `{"reference_number":"` + r.ref + `","outcome":"reverse","reason":"wrong amount","evidence":"ticket 17"}`
	if status, raw, _ := send(http.MethodPost, path, body, *r.alice.OwnerRef, "k0"); status != http.StatusForbidden {
		t.Fatalf("a customer settling = %d: %s", status, raw)
	}
	status, first, proposal := send(http.MethodPost, path, body, "ops-a", "k1")
	if status != http.StatusCreated {
		t.Fatalf("propose = %d: %s", status, first)
	}
	if _, again, _ := send(http.MethodPost, path, body, "ops-a", "k1"); again != first {
		t.Errorf("repeated = %s, want %s", again, first)
	}
	one := path + "/" + proposal["id"].(string)
	if status, raw, got := send(http.MethodGet, one, "", "ops-b", "k3"); status != http.StatusOK || got["account_status"] != "frozen" {
		t.Fatalf("read = %d: %s", status, raw)
	}
	for range 2 {
		status, raw, got := send(http.MethodPost, one+"/approve", `{"reason":"agreed"}`, "ops-b", "k2")
		if status != http.StatusOK || got["status"] != "settled" || got["account_status"] != "active" {
			t.Fatalf("approve = %d: %s", status, raw)
		}
	}
	if n := count(t, r.pool, `SELECT count(*) FROM transactions WHERE reverses_id IS NOT NULL`); n != 1 {
		t.Errorf("%d reversals, want 1", n)
	}
}
