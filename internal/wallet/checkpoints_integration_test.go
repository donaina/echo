//go:build integration

package wallet_test

import (
	"context"
	"math/rand"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/donaina/echo/internal/ledger"
)

// fullBalance is the unfiltered sum the checkpoint must agree with.
func fullBalance(t *testing.T, pool *pgxpool.Pool, accountID string) int64 {
	t.Helper()
	var n int64
	if err := pool.QueryRow(context.Background(),
		`SELECT COALESCE(SUM(delta_minor), 0) FROM entries WHERE account_id = $1`,
		accountID).Scan(&n); err != nil {
		t.Fatalf("full balance: %v", err)
	}
	return n
}

func TestCheckpointDerivationEqualsFullRecomputation(t *testing.T) {
	s, pool := setup(t)
	ctx := context.Background()
	settlement := mustSystemAccount(t, s, ledger.AccountSettlement)
	alice := openAccount(t, s, ledger.AccountWallet, strPtr("user-alice"))
	bob := openAccount(t, s, ledger.AccountWallet, strPtr("user-bob"))

	fund(t, s, settlement, alice, 100_000)
	r := rand.New(rand.NewSource(42))
	for i := 0; i < 60; i++ {
		// Random movements, with a checkpoint at random points in the run.
		if r.Intn(6) == 0 {
			for _, acc := range []ledger.Account{alice, bob} {
				if _, err := s.CreateCheckpoint(ctx, acc.ID); err != nil {
					t.Fatalf("CreateCheckpoint: %v", err)
				}
			}
		}
		amount := ledger.AmountMinor(r.Intn(500) + 1)
		if r.Intn(2) == 0 {
			fund(t, s, settlement, alice, amount)
		} else {
			if _, err := s.InternalTransfer(ctx, asOwner(alice), alice.ID, bob.ID, amount, "NGN", "", "corr"); err != nil {
				t.Fatalf("transfer %d: %v", i, err)
			}
		}
	}

	for _, acc := range []ledger.Account{alice, bob, settlement} {
		derived, err := s.Balance(ctx, acc.ID)
		if err != nil {
			t.Fatalf("Balance(%s): %v", acc.Type, err)
		}
		if int64(derived) != fullBalance(t, pool, acc.ID) {
			t.Fatalf("%s derives %d, entries sum to %d", acc.Type, derived, fullBalance(t, pool, acc.ID))
		}
		ok, err := s.VerifyCheckpoint(ctx, acc.ID)
		if err != nil || !ok {
			t.Fatalf("%s does not verify: %v", acc.Type, err)
		}
	}
}

// TestWrongCheckpointIsDeletedNotRepaired is Article II's teeth: a cache that
// disagrees with the entries is removed, and derivation falls back to the
// entries themselves.
func TestWrongCheckpointIsDeletedNotRepaired(t *testing.T) {
	s, pool := setup(t)
	ctx := context.Background()
	settlement := mustSystemAccount(t, s, ledger.AccountSettlement)
	alice := openAccount(t, s, ledger.AccountWallet, strPtr("user-alice"))
	fund(t, s, settlement, alice, 1_000)

	if _, err := s.CreateCheckpoint(ctx, alice.ID); err != nil {
		t.Fatalf("CreateCheckpoint: %v", err)
	}

	// Corrupt the cache the way a bad write path would: a checkpoint that
	// claims a balance the entries do not support.
	if _, err := pool.Exec(ctx,
		`UPDATE balance_checkpoints SET balance_minor = balance_minor + 1 WHERE account_id = $1`,
		alice.ID); err != nil {
		t.Fatalf("corrupt checkpoint: %v", err)
	}
	if before, err := s.Balance(ctx, alice.ID); err != nil || before != 1_001 {
		t.Fatalf("derivation did not follow the corrupted cache: %d, %v", before, err)
	}

	ok, err := s.VerifyCheckpoint(ctx, alice.ID)
	if ok || err == nil {
		t.Fatalf("verification passed a wrong checkpoint: ok=%v err=%v", ok, err)
	}

	var remaining int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM balance_checkpoints WHERE account_id = $1`, alice.ID).Scan(&remaining); err != nil {
		t.Fatalf("count: %v", err)
	}
	if remaining != 0 {
		t.Fatalf("%d checkpoints survived; a wrong cache must be deleted", remaining)
	}
	if after, err := s.Balance(ctx, alice.ID); err != nil || after != 1_000 {
		t.Fatalf("fallback derivation = %d, %v; want 1000", after, err)
	}
}

func TestIntegritySweepReportsNothingOnACleanLedger(t *testing.T) {
	s, _ := setup(t)
	ctx := context.Background()
	settlement := mustSystemAccount(t, s, ledger.AccountSettlement)
	alice := openAccount(t, s, ledger.AccountWallet, strPtr("user-alice"))
	fund(t, s, settlement, alice, 500)
	if _, err := s.CreateCheckpoint(ctx, alice.ID); err != nil {
		t.Fatalf("CreateCheckpoint: %v", err)
	}

	checked, breaks, err := s.IntegritySweep(ctx, 100)
	if err != nil {
		t.Fatalf("IntegritySweep: %v", err)
	}
	if checked == 0 {
		t.Fatal("the sweep checked nothing")
	}
	if breaks != 0 {
		t.Fatalf("breaks = %d on a clean ledger", breaks)
	}
}
