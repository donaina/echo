//go:build integration

package wallet_test

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/oklog/ulid/v2"

	"github.com/donaina/echo/internal/ledger"
	apperr "github.com/donaina/echo/internal/platform/errors"
	"github.com/donaina/echo/internal/wallet"
)

func checkpoint(t *testing.T, s *wallet.Store, accounts ...ledger.Account) {
	t.Helper()
	for _, a := range accounts {
		if _, err := s.CreateCheckpoint(context.Background(), a.ID); err != nil {
			t.Fatalf("CreateCheckpoint: %v", err)
		}
	}
}

func assertExact(t *testing.T, s *wallet.Store, pool *pgxpool.Pool, accounts ...ledger.Account) {
	t.Helper()
	for _, a := range accounts {
		if got, want := int64(balance(t, s, a.ID)), fullBalance(t, pool, a.ID); got != want {
			t.Errorf("%s %s derives %d, its entries sum to %d", a.Type, a.ID, got, want)
		}
	}
}

// TestReversalIsCountedAfterACheckpoint: a reversal is stamped before it waits
// for the account locks, and a checkpoint can be written while it waits.
func TestReversalIsCountedAfterACheckpoint(t *testing.T) {
	s, pool := setup(t)
	ctx := context.Background()
	settlement := mustSystemAccount(t, s, ledger.AccountSettlement)
	alice := openAccount(t, s, ledger.AccountWallet, strPtr("user-alice"))
	bob := openAccount(t, s, ledger.AccountWallet, strPtr("user-bob"))
	fund(t, s, settlement, alice, 1_000)
	move := func(amount ledger.AmountMinor) ledger.Transaction {
		tx, err := s.InternalTransfer(ctx, asOwner(alice), alice.ID, bob.ID, amount, "NGN", "", "corr")
		if err != nil {
			t.Fatalf("transfer: %v", err)
		}
		return tx
	}

	wrong := move(400)
	asked := time.Now().UTC()
	time.Sleep(2 * time.Millisecond)
	move(100)
	checkpoint(t, s, alice, bob)
	if _, err := s.Reverse(ctx, remedy(), wrong.ID, "corr", "wrong payee", asked); err != nil {
		t.Fatalf("Reverse: %v", err)
	}

	assertExact(t, s, pool, alice, bob)
	_, err := s.Withdraw(ctx, asOwner(bob), bob.ID, 500, "NGN", "", "", "corr")
	if !hasCode(err, apperr.InsufficientFunds) {
		t.Fatalf("withdrawing 500 from a balance of 100 = %v", err)
	}
}

// TestMovementsAreCountedWhenAnotherClockIsAhead: the wallet runs as several
// processes. One whose clock is ahead leaves a checkpoint in this one's future.
func TestMovementsAreCountedWhenAnotherClockIsAhead(t *testing.T) {
	s, pool := setup(t)
	ctx := context.Background()
	settlement := mustSystemAccount(t, s, ledger.AccountSettlement)
	alice := openAccount(t, s, ledger.AccountWallet, strPtr("user-alice"))
	bob := openAccount(t, s, ledger.AccountWallet, strPtr("user-bob"))
	postAt(t, s, []ledger.Leg{
		{AccountID: settlement.ID, DeltaMinor: -1_000, Currency: "NGN"},
		{AccountID: alice.ID, DeltaMinor: 1_000, Currency: "NGN"},
	}, ledger.FundWallet, time.Now().UTC().Add(5*time.Second))
	checkpoint(t, s, alice, settlement)

	must := func(what string, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		assertExact(t, s, pool, alice, bob, settlement)
		checkpoint(t, s, alice, bob, settlement) // the next movement meets a fresh boundary
	}
	_, err := s.Withdraw(ctx, asOwner(alice), alice.ID, 100, "NGN", "", "", "corr")
	must("withdraw", err)
	_, err = s.InternalTransfer(ctx, asOwner(alice), alice.ID, bob.ID, 200, "NGN", "", "corr")
	must("transfer", err)
	_, err = s.Fund(ctx, operator(), alice.ID, 50, "NGN", "", "", "corr")
	must("fund", err)
	hold := ulid.Make().String()
	_, err = s.PlaceHold(ctx, saga(alice), hold, alice.ID, 300, "NGN", "", time.Minute)
	must("hold", err)
	_, _, err = s.Capture(ctx, saga(alice), hold, "settlement", time.Time{})
	must("capture", err)

	if got := balance(t, s, alice.ID); got != 450 {
		t.Fatalf("alice = %d, want 450", got)
	}
}
