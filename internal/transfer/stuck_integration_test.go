//go:build integration

package transfer_test

import (
	"context"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/donaina/echo/internal/transfer"
)

// gauge reads one series of a transfer gauge from the default registry.
func gauge(t *testing.T, name, state string) (float64, bool) {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range families {
		if f.GetName() != name {
			continue
		}
		for _, m := range f.GetMetric() {
			for _, l := range m.GetLabel() {
				if l.GetName() == "state" && l.GetValue() == state {
					return m.GetGauge().GetValue(), true
				}
			}
		}
	}
	return 0, false
}

// refresh reports the saga gauges once.
func refresh(s *transfer.Store) {
	if err := s.RefreshStates(context.Background()); err != nil {
		panic(err)
	}
}

// TestStateGaugeDrainsToZero: a state the last saga left reads zero. A gauge
// that keeps its last count says a transfer is stuck when none is, and the
// alert that reads it never clears.
func TestStateGaugeDrainsToZero(t *testing.T) {
	f := newFixture(t)
	f.wallet.fund("alice", 1_000)
	s := f.create(t, "alice", 250)

	refresh(f.store)
	if got, _ := gauge(t, "echo_transfer_sagas_by_state", transfer.StateReceived); got != 1 {
		t.Fatalf("received = %v, want 1", got)
	}
	f.runUntilTerminal(t, s.ID)
	refresh(f.store)
	if got, ok := gauge(t, "echo_transfer_sagas_by_state", transfer.StateReceived); !ok || got != 0 {
		t.Fatalf("received = %v (reported %v) after it drained, want 0", got, ok)
	}
}

// TestOldestSagaAgeIsReported: one transfer stuck among many that move is
// still stuck. The age of the oldest saga in each state is what says so,
// resolving included.
func TestOldestSagaAgeIsReported(t *testing.T) {
	f := newFixture(t)
	f.wallet.fund("alice", 1_000)
	s := f.create(t, "alice", 250)
	f.dest.Script(s.ID, transfer.Unknown)
	for range 20 {
		if _, err := f.orch.RunOnce(context.Background()); err != nil {
			t.Fatal(err)
		}
		if got, _ := f.store.Get(context.Background(), s.ID); got.State == transfer.StateResolving {
			break
		}
	}
	if _, err := f.pool.Exec(context.Background(),
		`UPDATE transfer_sagas SET state_entered_at = now() - interval '2 hours' WHERE id = $1`, s.ID); err != nil {
		t.Fatal(err)
	}
	refresh(f.store)
	if got, _ := gauge(t, "echo_transfer_saga_oldest_seconds", transfer.StateResolving); got < 7_000 {
		t.Fatalf("oldest resolving = %vs, want about two hours", got)
	}

	f.dest.OnEnquiry(s.ID, transfer.Applied)
	f.runUntilTerminal(t, s.ID)
	refresh(f.store)
	if got, _ := gauge(t, "echo_transfer_saga_oldest_seconds", transfer.StateResolving); got != 0 {
		t.Fatalf("oldest resolving = %vs after it resolved, want 0", got)
	}
}

// TestResolvingWithoutAnInstructionWaitsForAnOperator: a saga parked before
// instructions were recorded ahead of the send has nothing to ask the switch
// about. It neither refunds nor sends, and says why it is waiting.
func TestResolvingWithoutAnInstructionWaitsForAnOperator(t *testing.T) {
	r := newRailRig(t)
	s := r.create(t, "alice", 2_000)
	for range 10 {
		got, _ := r.store.Get(context.Background(), s.ID)
		if got.State == transfer.StateDebited {
			break
		}
		if _, err := r.orch.RunOnce(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := r.pool.Exec(context.Background(),
		`UPDATE transfer_sagas SET state = 'resolving' WHERE id = $1 AND state = 'debited'`, s.ID); err != nil {
		t.Fatal(err)
	}

	got := r.drive(t, s.ID)
	if got.State != transfer.StateResolving || r.sim.transfers != 0 {
		t.Fatalf("state = %s, sends = %d; want resolving and none", got.State, r.sim.transfers)
	}
	if b := r.wallet.balanceOf("alice"); b != 8_000 {
		t.Fatalf("alice = %d, want the debit to stand", b)
	}
	var lastErr string
	if err := r.pool.QueryRow(context.Background(),
		`SELECT coalesce(last_error, '') FROM transfer_sagas WHERE id = $1`, s.ID).Scan(&lastErr); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(lastErr, "no outbound instruction") {
		t.Fatalf("last_error = %q, want it to say no instruction was recorded", lastErr)
	}
}
