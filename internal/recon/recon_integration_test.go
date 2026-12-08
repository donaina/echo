//go:build integration

package recon_test

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	reconmigrations "github.com/donaina/echo/db/recon"
	"github.com/donaina/echo/internal/platform/migrate"
	"github.com/donaina/echo/internal/platform/postgres"
	"github.com/donaina/echo/internal/platform/testkit"
	"github.com/donaina/echo/internal/recon"
)

type fakePayments []recon.Payment

func (f fakePayments) Between(context.Context, time.Time, time.Time, string) ([]recon.Payment, error) {
	return f, nil
}

type fakeStatement []recon.CoreEntry

func (f fakeStatement) Day(context.Context, time.Time, string) ([]recon.CoreEntry, error) {
	return f, nil
}

func setup(t *testing.T, payments []recon.Payment, core []recon.CoreEntry) (*recon.Service, *recon.Store, *pgxpool.Pool) {
	t.Helper()
	ctx := context.Background()
	pool, err := postgres.NewPool(ctx, testkit.Postgres(t), 4)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(pool.Close)
	if err := migrate.Up(ctx, pool, reconmigrations.Migrations); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	store := recon.NewStore(pool)
	return recon.NewService(store, fakePayments(payments), fakeStatement(core)), store, pool
}

func posting(ref string, amount int64) recon.Payment {
	return recon.Payment{ReferenceNumber: ref, AccountID: "acct-1", AmountMinor: amount,
		Currency: "NGN", Status: "posted"}
}

var day = time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC)

// TestRunFindsEveryKindOfDisagreement is the reconciliation's reason to exist:
// a missing booking, an extra one, a wrong amount and a duplicate each open a
// break of their own kind.
func TestRunFindsEveryKindOfDisagreement(t *testing.T) {
	payments := []recon.Payment{
		posting("ECHO-1", 1_000), // matched
		posting("ECHO-2", 2_000), // missing in core
		posting("ECHO-3", 3_000), // amount mismatch
		posting("ECHO-5", 5_000), // duplicate in core
	}
	core := []recon.CoreEntry{
		{ReferenceNumber: "ECHO-1", AmountMinor: 1_000, Currency: "NGN"},
		{ReferenceNumber: "ECHO-3", AmountMinor: 2_999, Currency: "NGN"},
		{ReferenceNumber: "ECHO-5", AmountMinor: 5_000, Currency: "NGN"},
		{ReferenceNumber: "ECHO-5", AmountMinor: 5_000, Currency: "NGN"},
		{ReferenceNumber: "ECHO-9", AmountMinor: 9_000, Currency: "NGN"}, // missing in payments
	}
	svc, store, _ := setup(t, payments, core)

	run, err := svc.Run(context.Background(), recon.RunOptions{
		Kind: "core-daily", BusinessDate: day, Currency: "NGN",
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if run.Matched != 1 {
		t.Fatalf("matched = %d, want 1", run.Matched)
	}
	if run.Status != "succeeded" {
		t.Fatalf("status = %q", run.Status)
	}

	breaks, err := store.Breaks(context.Background(), "", "", 100)
	if err != nil {
		t.Fatalf("Breaks: %v", err)
	}
	kinds := map[string]int{}
	for _, b := range breaks {
		kinds[b.Kind]++
		if b.Severity == "" {
			t.Fatalf("break %s has no severity", b.ID)
		}
	}
	for _, want := range []string{
		recon.MissingInCore, recon.MissingInPayments, recon.AmountMismatch, recon.DuplicateInCore,
	} {
		if kinds[want] == 0 {
			t.Errorf("no %s break; kinds = %v", want, kinds)
		}
	}
}

func TestRerunDoesNotDuplicateOpenBreaks(t *testing.T) {
	payments := []recon.Payment{posting("ECHO-2", 2_000)}
	svc, store, _ := setup(t, payments, nil)
	ctx := context.Background()

	for i := 0; i < 3; i++ {
		if _, err := svc.Run(ctx, recon.RunOptions{BusinessDate: day, Currency: "NGN"}); err != nil {
			t.Fatalf("Run %d: %v", i, err)
		}
	}
	breaks, err := store.Breaks(ctx, "", "", 100)
	if err != nil {
		t.Fatalf("Breaks: %v", err)
	}
	if len(breaks) != 1 {
		t.Fatalf("%d breaks for one disagreement, want 1", len(breaks))
	}
}

func TestBreakLifecycleNeedsEvidence(t *testing.T) {
	payments := []recon.Payment{posting("ECHO-2", 2_000)}
	svc, store, pool := setup(t, payments, nil)
	ctx := context.Background()

	if _, err := svc.Run(ctx, recon.RunOptions{BusinessDate: day, Currency: "NGN"}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	breaks, _ := store.Breaks(ctx, "open", "", 10)
	if len(breaks) != 1 {
		t.Fatalf("want one open break, got %d", len(breaks))
	}
	b := breaks[0]

	assigned, err := svc.Assign(ctx, b.ID, "operator-1", "ops-alice")
	if err != nil {
		t.Fatalf("Assign: %v", err)
	}
	if assigned.Status != "assigned" || assigned.AssignedTo == nil || *assigned.AssignedTo != "ops-alice" {
		t.Fatalf("assigned = %+v", assigned)
	}

	if _, err := svc.Resolve(ctx, b.ID, "operator-1", "", map[string]any{"posted": "again"}); err == nil {
		t.Fatal("resolved a break with no note")
	}
	if _, err := svc.Resolve(ctx, b.ID, "operator-1", "posted it again", nil); err == nil {
		t.Fatal("resolved a break with no evidence")
	}

	resolved, err := svc.Resolve(ctx, b.ID, "operator-1", "posted it again with ECHO-2",
		map[string]any{"core_reference": "core-ECHO-2"})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if resolved.Status != "resolved" || resolved.ResolvedAt == nil {
		t.Fatalf("resolved = %+v", resolved)
	}

	var events int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM break_events WHERE break_id = $1`, b.ID).Scan(&events); err != nil {
		t.Fatalf("count events: %v", err)
	}
	if events < 3 { // opened, assigned, resolved
		t.Fatalf("break_events = %d, want the whole history", events)
	}

	// A later run that still disagrees opens a new break: resolution is the
	// proof for the old one, not a promise about the future.
	if _, err := svc.Run(ctx, recon.RunOptions{BusinessDate: day, Currency: "NGN"}); err != nil {
		t.Fatalf("Run after resolve: %v", err)
	}
	reopened, _ := store.Breaks(ctx, "open", "", 10)
	if len(reopened) != 1 {
		t.Fatalf("open breaks after rerun = %d, want 1", len(reopened))
	}
}
