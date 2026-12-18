//go:build integration

package wallet_test

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/donaina/echo/internal/ledger"
	"github.com/donaina/echo/internal/wallet"
)

// refuseAudit makes every audit write fail until the returned func is called.
func refuseAudit(t *testing.T, pool *pgxpool.Pool) (allow func()) {
	t.Helper()
	exec(t, pool, `ALTER TABLE audit_log ADD CONSTRAINT refuse_audit CHECK (false) NOT VALID`)
	return func() { exec(t, pool, `ALTER TABLE audit_log DROP CONSTRAINT refuse_audit`) }
}

func count(t *testing.T, pool *pgxpool.Pool, sql string) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), sql).Scan(&n); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return n
}

// TestCommandWithoutItsAuditDoesNotHappen: a command and its audit row commit
// together. If the row cannot be written, the command has not happened.
func TestCommandWithoutItsAuditDoesNotHappen(t *testing.T) {
	s, pool := setup(t)
	ctx := context.Background()
	s.WithStatementsDir(t.TempDir())
	settlement := mustSystemAccount(t, s, ledger.AccountSettlement)
	alice := openAccount(t, s, ledger.AccountWallet, strPtr("user-alice"))
	fund(t, s, settlement, alice, 1_000)
	svc := wallet.NewService(s)
	place := func() (ledger.Hold, error) {
		return svc.PlaceReviewHold(ctx, backOffice(), wallet.ReviewHoldCommand{
			AccountID: alice.ID, AmountMinor: 400, Currency: "NGN", Reason: "suspected fraud",
		})
	}

	allow := refuseAudit(t, pool)
	if _, err := place(); err == nil {
		t.Error("a review hold was placed without its audit row")
	}
	if n := count(t, pool, `SELECT count(*) FROM holds WHERE kind = 'review'`); n != 0 {
		t.Errorf("review holds = %d after a failed audit, want 0", n)
	}
	allow()

	hold, err := place()
	if err != nil {
		t.Fatalf("PlaceReviewHold: %v", err)
	}
	allow = refuseAudit(t, pool)
	if _, err := svc.ReleaseReviewHold(ctx, backOffice(), hold.ID, "cleared"); err == nil {
		t.Error("a review hold was released without its audit row")
	}
	if got := availableOf(t, s, alice.ID); got != 600 {
		t.Errorf("available = %d after a failed audit, want 600: still held", got)
	}

	from, to := time.Now().UTC().AddDate(0, 0, -1), time.Now().UTC().AddDate(0, 0, 1)
	if _, err := svc.RequestStatement(ctx, backOffice(), alice.ID, from, to, "customer asked"); err == nil {
		t.Error("a statement was issued without its audit row")
	}
	if n := count(t, pool, `SELECT count(*) FROM statements`); n != 0 {
		t.Errorf("statements = %d after a failed audit, want 0", n)
	}
	allow()

	if n := count(t, pool, `SELECT count(*) FROM audit_log`); n != 1 {
		t.Errorf("audit rows = %d, want 1: the one hold that was placed", n)
	}
}
