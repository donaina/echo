//go:build integration

package transfer_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/donaina/echo/internal/transfer"
	"github.com/donaina/echo/internal/transfer/rail"
)

// probeRail is the simulator with a name enquiry that can fail, and a memory
// of what it was asked.
type probeRail struct {
	*rail.Simulator
	enquiryDown  bool
	dieOnSend    bool         // the worker dies between deciding to send and sending
	answer       *rail.Result // what the switch says to a send, instead of the simulator
	transfers    int
	enquiries    int
	sentSession  string
	askedSession string
}

func (r *probeRail) NameEnquiry(ctx context.Context, account, bank string) (rail.Enquiry, error) {
	r.enquiries++
	if r.enquiryDown {
		return rail.Enquiry{}, errors.New("name enquiry timed out")
	}
	return r.Simulator.NameEnquiry(ctx, account, bank)
}

func (r *probeRail) Transfer(ctx context.Context, req rail.Request) (rail.Result, error) {
	if r.dieOnSend {
		panic("worker died")
	}
	r.transfers++
	r.sentSession = req.SessionID
	res, err := r.Simulator.Transfer(ctx, req)
	if r.answer != nil {
		return *r.answer, err
	}
	return res, err
}

func (r *probeRail) StatusQuery(ctx context.Context, session, instruction string) (rail.Result, error) {
	r.askedSession = session
	return r.Simulator.StatusQuery(ctx, session, instruction)
}

type railRig struct {
	*fixture
	sim  *probeRail
	cal  *transfer.Calendar
	dest *transfer.RailDestination
	orch *transfer.Orchestrator
}

func newRailRig(t *testing.T) *railRig {
	t.Helper()
	f := newFixture(t)
	f.wallet.fund("alice", 10_000)
	sim := &probeRail{Simulator: rail.NewSimulator()}
	cal := transfer.NewCalendar(f.store, 0, 24, nil)
	dest := transfer.NewRailDestination(sim, cal, f.store, "000", discard())
	orch := transfer.NewOrchestrator(f.store, f.wallet, dest, discard())
	orch.Backoff = time.Millisecond
	orch.Lease = time.Second
	return &railRig{fixture: f, sim: sim, cal: cal, dest: dest, orch: orch}
}

// lostAttempt takes the saga to sending, as a worker does, then runs the
// credit step as one that dies before it records what the switch said: the
// saga is still sending, and will run it again.
func (r *railRig) lostAttempt(t *testing.T, s transfer.Saga) {
	t.Helper()
	for range 10 {
		got, err := r.store.Get(context.Background(), s.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.State == transfer.StateSending {
			break
		}
		if got.State != transfer.StateReceived && got.State != transfer.StateReserved {
			t.Fatalf("state = %s before the credit step", got.State)
		}
		if _, err := r.orch.RunOnce(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	defer func() { _ = recover() }()
	_, _ = r.dest.Credit(context.Background(), transfer.CreditRequest{
		Reference: s.ID, Source: s.Request.FromAccount, Destination: s.Request.Destination,
		AmountMinor: s.Request.AmountMinor, Currency: s.Request.Currency,
	})
}

// drive steps the saga until it is terminal or has had ample chances.
func (r *railRig) drive(t *testing.T, id string) transfer.Saga {
	t.Helper()
	var s transfer.Saga
	for range 60 {
		if _, err := r.orch.RunOnce(context.Background()); err != nil {
			t.Fatalf("RunOnce: %v", err)
		}
		var err error
		if s, err = r.store.Get(context.Background(), id); err != nil {
			t.Fatalf("Get: %v", err)
		}
		if s.State == transfer.StateCompleted || s.State == transfer.StateFailed {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	return s
}

// TestSentInstructionIsNeverRefundedOnAGuess: the switch paid out and the
// worker died before recording it. Nothing the retry meets on its way back to
// the switch says the money did not move.
func TestSentInstructionIsNeverRefundedOnAGuess(t *testing.T) {
	obstacles := map[string]func(*railRig){
		"name enquiry is down": func(r *railRig) { r.sim.enquiryDown = true },
		"the session closed":   func(r *railRig) { r.cal.CutoffHour = 0 },
		"nothing is wrong":     func(*railRig) {},
	}
	for name, obstruct := range obstacles {
		t.Run(name, func(t *testing.T) {
			r := newRailRig(t)
			s := r.create(t, "alice", 2_000)
			r.lostAttempt(t, s)
			if !r.sim.Applied(s.ID) {
				t.Fatal("the lost attempt did not reach the switch")
			}
			obstruct(r)

			if got := r.drive(t, s.ID); got.State != transfer.StateCompleted {
				t.Errorf("state = %s, want completed", got.State)
			}
			if got := r.wallet.balanceOf("alice"); got != 8_000 {
				t.Errorf("alice = %d, want 8000: the switch paid out 2000", got)
			}
			if r.sim.transfers != 1 {
				t.Errorf("sent %d times, want once", r.sim.transfers)
			}
		})
	}
}

// TestUnconfirmedSendParks: the worker died around the send and the switch
// cannot say. The saga waits; it neither refunds nor sends again.
func TestUnconfirmedSendParks(t *testing.T) {
	r := newRailRig(t)
	s := r.create(t, "alice", 2_000)
	r.sim.dieOnSend = true
	r.lostAttempt(t, s)
	r.sim.dieOnSend = false

	if got := r.drive(t, s.ID); got.State != transfer.StateResolving {
		t.Fatalf("state = %s, want resolving", got.State)
	}
	if got, held := r.wallet.balanceOf("alice"), r.wallet.openHolds("alice"); got != 10_000 || held != 2_000 || r.sim.transfers != 0 {
		t.Fatalf("alice = %d, held = %d, sends = %d; want 10000, 2000 held and none", got, held, r.sim.transfers)
	}

	r.sim.OnQuery(s.ID, rail.Rejected)
	if got := r.drive(t, s.ID); got.State != transfer.StateFailed {
		t.Fatalf("state = %s after the switch refused it", got.State)
	}
	if got, held := r.wallet.balanceOf("alice"), r.wallet.openHolds("alice"); got != 10_000 || held != 0 {
		t.Fatalf("alice = %d, held = %d; want 10000 and the hold released", got, held)
	}
}

// TestNothingIsSentUnrecorded: if the instruction cannot be recorded it is
// not sent, and the step waits rather than refunding or parking.
func TestNothingIsSentUnrecorded(t *testing.T) {
	r := newRailRig(t)
	s := r.create(t, "alice", 2_000)
	exec := func(sql string) {
		if _, err := r.pool.Exec(context.Background(), sql); err != nil {
			t.Fatal(err)
		}
	}
	exec(`ALTER TABLE rail_instructions RENAME TO away`)
	if got := r.drive(t, s.ID); got.State != transfer.StateSending || r.sim.transfers != 0 {
		t.Fatalf("state = %s, sends = %d; want sending and none", got.State, r.sim.transfers)
	}
	exec(`ALTER TABLE away RENAME TO rail_instructions`)
	exec(`UPDATE transfer_sagas SET next_attempt_at = now(), attempts = 0`)
	if got := r.drive(t, s.ID); got.State != transfer.StateCompleted || r.sim.transfers != 1 {
		t.Fatalf("state = %s, sends = %d; want completed and one", got.State, r.sim.transfers)
	}
}

// TestEnquiryNamesTheSessionItWasSentIn, and its answer reaches settlement.
func TestEnquiryNamesTheSessionItWasSentIn(t *testing.T) {
	r := newRailRig(t)
	ctx := context.Background()
	s := r.create(t, "alice", 2_000)
	r.sim.Script(s.ID, rail.Unknown)
	if got := r.drive(t, s.ID); got.State != transfer.StateResolving {
		t.Fatalf("state = %s, want resolving", got.State)
	}

	// It went out yesterday; the answer comes today.
	yesterday := time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -1)
	if _, err := r.store.EnsureSession(ctx, "nip-yesterday", yesterday, yesterday, yesterday.Add(24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := r.pool.Exec(ctx, `UPDATE rail_instructions SET session_id = 'nip-yesterday'`); err != nil {
		t.Fatal(err)
	}
	r.sim.OnQuery(s.ID, rail.Applied)
	if got := r.drive(t, s.ID); got.State != transfer.StateCompleted {
		t.Fatalf("state = %s, want completed", got.State)
	}
	if r.sim.askedSession != "nip-yesterday" {
		t.Errorf("asked about session %q", r.sim.askedSession)
	}
	if got := r.wallet.holds[s.ID].valueDate; !got.Equal(yesterday) {
		t.Errorf("captured on %s, want yesterday: the day the switch settles it", got)
	}
	cycle, err := r.store.SettleCycle(ctx, yesterday, "NGN")
	if err != nil {
		t.Fatal(err)
	}
	if cycle.OutboundMinor != 2_000 {
		t.Errorf("settled outbound = %d, want 2000", cycle.OutboundMinor)
	}
}

// TestUnmappedRefusalIsNotRefunded: the switch paid out but answered with a
// code the table does not know. The saga asks rather than refunding.
func TestUnmappedRefusalIsNotRefunded(t *testing.T) {
	r := newRailRig(t)
	s := r.create(t, "alice", 2_000)
	r.sim.answer = &rail.Result{Status: rail.Rejected, Code: "ZZ", Detail: "new code"}

	if got := r.drive(t, s.ID); got.State != transfer.StateCompleted {
		t.Fatalf("state = %s, want completed after the status query", got.State)
	}
	if got := r.wallet.balanceOf("alice"); got != 8_000 {
		t.Fatalf("alice = %d, want 8000: the switch paid out 2000", got)
	}
}

// TestLateResponseIsNotRefunded: code 68 is a late response, and the switch
// may have applied the transfer before it answered. The saga asks.
func TestLateResponseIsNotRefunded(t *testing.T) {
	r := newRailRig(t)
	s := r.create(t, "alice", 2_000)
	r.sim.answer = &rail.Result{Status: rail.Rejected, Code: "68", Detail: "late response"}

	if got := r.drive(t, s.ID); got.State != transfer.StateCompleted {
		t.Fatalf("state = %s, want completed after the status query", got.State)
	}
	if got := r.wallet.balanceOf("alice"); got != 8_000 {
		t.Fatalf("alice = %d, want 8000: the switch paid out 2000", got)
	}
}
