//go:build integration

package transfer_test

import (
	"context"
	"testing"

	"github.com/oklog/ulid/v2"

	"github.com/donaina/echo/internal/transfer"
)

// createTo opens a transfer of 2000 from alice to the given account.
func (r *railRig) createTo(t *testing.T, destination string) transfer.Saga {
	t.Helper()
	s, err := r.store.Create(context.Background(), ulid.Make().String(), "t_main", "test", "corr-1", transfer.Request{
		FromAccount: "alice", Destination: destination,
		AmountMinor: 2_000, Currency: "NGN", Reference: "ref-1",
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	return s
}

// everHeld reports whether the saga ever put a hold on the source.
func (w *fakeWallet) everHeld(holdID string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	_, ok := w.holds[holdID]
	return ok
}

// TestTransferIsRefusedBeforeMoneyMoves: a transfer the switch would refuse
// for a reason known up front fails without a hold, a debit or a refund.
func TestTransferIsRefusedBeforeMoneyMoves(t *testing.T) {
	cases := map[string]struct {
		destination string
		obstruct    func(*railRig)
		reason      string
	}{
		"no such account":      {"0123450000", func(*railRig) {}, "name_enquiry_failed"},
		"name enquiry is down": {"0123456789", func(r *railRig) { r.sim.enquiryDown = true }, "name_enquiry_failed"},
		"the session is closed": {"0123456789", func(r *railRig) { r.cal.CutoffHour = 0 },
			"rail_closed"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			r := newRailRig(t)
			c.obstruct(r)
			s := r.createTo(t, c.destination)

			got := r.drive(t, s.ID)
			if got.State != transfer.StateFailed {
				t.Fatalf("state = %s, want failed", got.State)
			}
			if got.FailureReason == nil || *got.FailureReason != c.reason {
				t.Errorf("failure reason = %s, want %s", deref(got.FailureReason), c.reason)
			}
			if r.wallet.everHeld(s.ID) {
				t.Error("a hold was placed on the source")
			}
			if got.CaptureTxID != nil {
				t.Error("the source was debited")
			}
			if r.sim.transfers != 0 {
				t.Errorf("sent %d instructions", r.sim.transfers)
			}
			if got := r.wallet.balanceOf("alice"); got != 10_000 {
				t.Errorf("alice = %d, want 10000", got)
			}
		})
	}
}

func deref(s *string) string {
	if s == nil {
		return "<none>"
	}
	return *s
}

// TestNameEnquiryIsAskedOnce: the answer is kept for the instruction's
// lifetime, so a send after the enquiry service went down still goes out.
func TestNameEnquiryIsAskedOnce(t *testing.T) {
	r := newRailRig(t)
	s := r.createTo(t, "0123456789")
	for range 5 {
		if _, err := r.orch.RunOnce(context.Background()); err != nil {
			t.Fatal(err)
		}
		got, _ := r.store.Get(context.Background(), s.ID)
		if got.State == transfer.StateReserved {
			break
		}
	}
	r.sim.enquiryDown = true

	if got := r.drive(t, s.ID); got.State != transfer.StateCompleted {
		t.Fatalf("state = %s, want completed", got.State)
	}
	if r.sim.enquiries != 1 {
		t.Errorf("asked %d times, want once", r.sim.enquiries)
	}
	if got := r.wallet.balanceOf("alice"); got != 8_000 || r.sim.transfers != 1 {
		t.Errorf("alice = %d, sends = %d; want 8000 and one", got, r.sim.transfers)
	}
}
