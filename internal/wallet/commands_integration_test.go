//go:build integration

package wallet_test

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/donaina/echo/internal/ledger"
	apperr "github.com/donaina/echo/internal/platform/errors"
	"github.com/donaina/echo/internal/wallet"
)

func availableOf(t *testing.T, s *wallet.Store, accountID string) int64 {
	t.Helper()
	money, err := s.Available(context.Background(), accountID)
	if err != nil {
		t.Fatalf("Available: %v", err)
	}
	return int64(money)
}

// backOffice is the operator acting through the gateway with the command
// scope the back office holds.
func backOffice() wallet.Actor {
	return wallet.Actor{
		Service: "gateway",
		Subject: "ops-user",
		Scopes:  []string{"command:execute", "wallet:read"},
	}
}

// TestReviewHoldIsTheBackOfficesAndCannotBeCaptured is Article IX and VIII at
// the command seam: the back office can stop money, only the back office can
// release it, and no automatic path may capture or expire it.
func TestReviewHoldIsTheBackOfficesAndCannotBeCaptured(t *testing.T) {
	s, pool := setup(t)
	ctx := context.Background()
	settlement := mustSystemAccount(t, s, ledger.AccountSettlement)
	alice := openAccount(t, s, ledger.AccountWallet, strPtr("user-alice"))
	fund(t, s, settlement, alice, 1_000)

	svc := wallet.NewService(s)
	hold, err := svc.PlaceReviewHold(ctx, backOffice(), wallet.ReviewHoldCommand{
		AccountID: alice.ID, AmountMinor: 400, Currency: "NGN",
		Reference: "case-1", Reason: "suspected fraud",
	})
	if err != nil {
		t.Fatalf("PlaceReviewHold: %v", err)
	}
	if hold.Kind != "review" || hold.Status != ledger.HoldOpen {
		t.Fatalf("hold = %+v", hold)
	}
	if got := availableOf(t, s, alice.ID); got != 600 {
		t.Fatalf("available = %d, want 600 with the review hold", got)
	}

	// The saga cannot capture it.
	if _, _, err := s.Capture(ctx, saga(alice), hold.ID, "", time.Time{}); !hasCode(err, apperr.Conflict) {
		t.Fatalf("capture of a review hold = %v, want conflict", err)
	}
	// The saga cannot release it either.
	if _, err := s.Release(ctx, saga(alice), hold.ID); !hasCode(err, apperr.Forbidden) {
		t.Fatalf("saga releasing a review hold = %v, want forbidden", err)
	}
	// And the sweeper leaves it alone.
	if n, err := s.ExpireHolds(ctx); err != nil || n != 0 {
		t.Fatalf("ExpireHolds = %d, %v; a review hold must not expire", n, err)
	}

	// The back office releases it.
	if _, err := svc.ReleaseReviewHold(ctx, backOffice(), hold.ID, "review found nothing"); err != nil {
		t.Fatalf("ReleaseReviewHold: %v", err)
	}
	if got := availableOf(t, s, alice.ID); got != 1_000 {
		t.Fatalf("available after release = %d, want 1000", got)
	}

	var audits int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM audit_log`).Scan(&audits); err != nil {
		t.Fatalf("audit: %v", err)
	}
	if audits != 2 { // place and release
		t.Fatalf("audit rows = %d, want 2", audits)
	}
}

// TestStatementTotalsMatchTheEntries: a statement is a view of facts, and its
// totals must equal the entries in range.
func TestStatementTotalsMatchTheEntries(t *testing.T) {
	s, pool := setup(t)
	ctx := context.Background()
	dir := t.TempDir()
	s.WithStatementsDir(dir)

	settlement := mustSystemAccount(t, s, ledger.AccountSettlement)
	alice := openAccount(t, s, ledger.AccountWallet, strPtr("user-alice"))
	bob := openAccount(t, s, ledger.AccountWallet, strPtr("user-bob"))
	fund(t, s, settlement, alice, 5_000)
	if _, err := s.InternalTransfer(ctx, asOwner(alice), alice.ID, bob.ID, 1_200, "NGN", "rent", "corr"); err != nil {
		t.Fatalf("transfer: %v", err)
	}

	from := time.Now().UTC().AddDate(0, 0, -1)
	to := time.Now().UTC().AddDate(0, 0, 1)
	statement, err := wallet.NewService(s).RequestStatement(ctx, backOffice(), alice.ID, from, to, "customer asked")
	if err != nil {
		t.Fatalf("RequestStatement: %v", err)
	}
	if statement.Status != "ready" {
		t.Fatalf("status = %q", statement.Status)
	}

	var sum int64
	if err := pool.QueryRow(ctx,
		`SELECT COALESCE(SUM(delta_minor),0) FROM entries WHERE account_id = $1`, alice.ID).Scan(&sum); err != nil {
		t.Fatalf("sum: %v", err)
	}
	if statement.Totals["net_minor"] != sum {
		t.Fatalf("statement net = %d, entries sum to %d", statement.Totals["net_minor"], sum)
	}
	if statement.Totals["net_minor"] != 3_800 {
		t.Fatalf("net = %d, want 5000 - 1200", statement.Totals["net_minor"])
	}
	if _, err := os.Stat(statement.Path); err != nil {
		t.Fatalf("statement file: %v", err)
	}
}
