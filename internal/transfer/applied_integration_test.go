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

// driveTo steps the saga until it reaches state, and fails if it does not.
func (r *railRig) driveTo(t *testing.T, id, state string) transfer.Saga {
	t.Helper()
	var s transfer.Saga
	for range 60 {
		var err error
		if s, err = r.store.Get(context.Background(), id); err != nil {
			t.Fatal(err)
		}
		if s.State == state {
			return s
		}
		if _, err := r.orch.RunOnce(context.Background()); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("state = %s, want %s", s.State, state)
	return s
}

func (r *railRig) money(t *testing.T, balance, held int64) {
	t.Helper()
	if b, h := r.wallet.balanceOf("alice"), r.wallet.openHolds("alice"); b != balance || h != held {
		t.Errorf("alice = %d with %d held, want %d with %d", b, h, balance, held)
	}
}

// TestRefusedTransferIsNeverDebited: the hold goes away and the ledger never
// moves, so the customer does not see a debit and a refund.
func TestRefusedTransferIsNeverDebited(t *testing.T) {
	r := newRailRig(t)
	s := r.create(t, "alice", 2_000)
	r.sim.Script(s.ID, rail.Rejected)
	got := r.driveTo(t, s.ID, transfer.StateFailed)
	if got.CaptureTxID != nil || len(r.wallet.txs) != 0 {
		t.Errorf("the source was debited: %v", r.wallet.txs)
	}
	if deref(got.FailureReason) != "destination_rejected" {
		t.Errorf("failure reason = %s", deref(got.FailureReason))
	}
	r.money(t, 10_000, 0)
}

// TestHoldOutlivesAnUnknownOutcome: a hold that expired while the switch was
// silent would let the customer spend what the switch then pays out.
func TestHoldOutlivesAnUnknownOutcome(t *testing.T) {
	r := newRailRig(t)
	s := r.create(t, "alice", 2_000)
	r.sim.Script(s.ID, rail.Unknown)
	r.driveTo(t, s.ID, transfer.StateResolving)
	r.wallet.expireHolds()
	r.money(t, 10_000, 2_000)

	r.sim.OnQuery(s.ID, rail.Applied)
	r.driveTo(t, s.ID, transfer.StateCompleted)
	r.money(t, 8_000, 0)
}

// TestNothingIsSentWithoutACommittedHold: a hold that lapsed, or an account
// frozen while the saga waited, stops the transfer before the switch sees it.
func TestNothingIsSentWithoutACommittedHold(t *testing.T) {
	for reason, obstruct := range map[string]func(*fakeWallet){
		"hold_expired":   (*fakeWallet).expireHolds,
		"account_frozen": func(w *fakeWallet) { w.freeze("alice") },
	} {
		t.Run(reason, func(t *testing.T) {
			r := newRailRig(t)
			s := r.create(t, "alice", 2_000)
			r.driveTo(t, s.ID, transfer.StateReserved)
			obstruct(r.wallet)
			got := r.driveTo(t, s.ID, transfer.StateFailed)
			if deref(got.FailureReason) != reason || r.sim.transfers != 0 {
				t.Errorf("failed with %s after %d sends", deref(got.FailureReason), r.sim.transfers)
			}
			r.money(t, 10_000, 0)
		})
	}
}

// TestAppliedTransferIsDebitedWhateverTheWalletSays: the switch paid. Even a
// refusal to capture is retried, never turned into a failed transfer.
func TestAppliedTransferIsDebitedWhateverTheWalletSays(t *testing.T) {
	for name, answer := range map[string]error{
		"unreachable": errors.New("connection refused"),
		"refuses":     &transfer.Rejection{Code: "validation_failed"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRailRig(t)
			s := r.create(t, "alice", 2_000)
			r.driveTo(t, s.ID, transfer.StateSending)
			r.wallet.captureErr = answer
			r.wallet.freeze("alice")
			if got := r.drive(t, s.ID); got.State != transfer.StateApplied {
				t.Fatalf("state = %s, want applied", got.State)
			}
			r.money(t, 10_000, 2_000)

			r.wallet.captureErr = nil
			if _, err := r.pool.Exec(context.Background(), `UPDATE transfer_sagas SET next_attempt_at = now()`); err != nil {
				t.Fatal(err)
			}
			got := r.driveTo(t, s.ID, transfer.StateCompleted)
			if got.CaptureTxID == nil || got.RemoteRef == nil || *got.RemoteRef == "" {
				t.Errorf("completed without its debit or the switch's reference: %+v", got)
			}
			r.money(t, 8_000, 0)
			if r.sim.transfers != 1 {
				t.Errorf("sent %d times", r.sim.transfers)
			}
		})
	}
}

// TestRefusalIsSavedBeforeTheMoneyIsReturned: the session closed, so nothing
// was sent, and the release reached the wallet but its answer did not come
// back. The session opening again must not send a transfer nothing is held for.
func TestRefusalIsSavedBeforeTheMoneyIsReturned(t *testing.T) {
	r := newRailRig(t)
	s := r.create(t, "alice", 2_000)
	r.driveTo(t, s.ID, transfer.StateSending)
	r.cal.CutoffHour = 0
	r.wallet.releaseErr = errors.New("timed out")
	if got := r.drive(t, s.ID); got.State != transfer.StateReleasing {
		t.Fatalf("state = %s, want releasing", got.State)
	}
	r.wallet.releaseErr = nil
	if err := r.wallet.Release(context.Background(), s.ID); err != nil {
		t.Fatal(err)
	}
	r.cal.CutoffHour = 24
	if _, err := r.pool.Exec(context.Background(), `UPDATE transfer_sagas SET next_attempt_at = now()`); err != nil {
		t.Fatal(err)
	}
	r.driveTo(t, s.ID, transfer.StateFailed)
	if r.sim.transfers != 0 {
		t.Fatal("sent a transfer whose hold was released")
	}
	r.money(t, 10_000, 0)
}

// TestSagaThatCapturedFirstFinishesThatWay: sagas in flight when ADR 0011 was
// deployed keep their one debit, or have it reversed.
func TestSagaThatCapturedFirstFinishesThatWay(t *testing.T) {
	states := map[string]bool{ // whether the old worker recorded its capture
		transfer.StateReserved: false, transfer.StateDebited: true, transfer.StateResolving: true,
	}
	for state, recorded := range states {
		for answer, balance := range map[transfer.CreditStatus]int64{transfer.Applied: 750, transfer.Rejected: 1_000} {
			t.Run(state+"/"+answer.String(), func(t *testing.T) {
				f := newFixture(t)
				ctx := context.Background()
				f.wallet.fund("alice", 1_000)
				s := f.create(t, "alice", 250)
				f.dest.Script(s.ID, answer)
				f.dest.OnEnquiry(s.ID, answer)
				if err := f.wallet.Hold(ctx, s.ID, "alice", 250, "NGN", "", time.Minute); err != nil {
					t.Fatal(err)
				}
				txID, err := f.wallet.Capture(ctx, s.ID, "", time.Time{})
				if err != nil {
					t.Fatal(err)
				}
				var known *string
				if recorded {
					known = &txID
				}
				if _, err := f.store.Advance(ctx, s.ID, transfer.StateReceived, state, nil, known, nil); err != nil {
					t.Fatal(err)
				}
				f.runUntilTerminal(t, s.ID)
				if got := f.wallet.balanceOf("alice"); got != balance || len(f.wallet.txs) != 1 {
					t.Errorf("alice = %d after %d debits, want %d after one", got, len(f.wallet.txs), balance)
				}
			})
		}
	}
}

// TestDatabaseRefusesACompletionWithoutADebit: a worker from before ADR 0011
// completes a resolved saga without capturing. During a deployment both run.
func TestDatabaseRefusesACompletionWithoutADebit(t *testing.T) {
	r := newRailRig(t)
	s := r.create(t, "alice", 2_000)
	r.sim.Script(s.ID, rail.Unknown)
	r.driveTo(t, s.ID, transfer.StateResolving)
	for _, to := range []string{transfer.StateCompleted, transfer.StateCompensating} {
		if _, err := r.store.Advance(context.Background(), s.ID, transfer.StateResolving, to, nil, nil, nil); err == nil {
			t.Errorf("%s was accepted with nothing captured", to)
		}
	}
}
