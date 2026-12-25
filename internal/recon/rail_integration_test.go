//go:build integration

package recon_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/donaina/echo/internal/recon"
)

type fakeCycle struct{ net int64 }

func (f fakeCycle) Cycle(context.Context, time.Time, string) (recon.Cycle, error) {
	return recon.Cycle{NetPositionMinor: f.net}, nil
}

func (f fakeCycle) ClosedSince(context.Context, time.Time) ([]recon.Cycle, error) { return nil, nil }

type fakeLedger struct{ net int64 }

func (f fakeLedger) RailNet(context.Context, time.Time, string) (int64, error) { return f.net, nil }

// TestRailSettlementMismatchIsCritical: the switch says it moved a net figure,
// the ledger moved another, and that is a critical break — never a warning.
func TestRailSettlementMismatchIsCritical(t *testing.T) {
	svc, store, _ := setup(t, nil, nil)
	ctx := context.Background()

	// Agreement first: no break.
	svc.WithRail(fakeCycle{net: 10_000}, fakeLedger{net: -10_000})
	run, err := svc.RunRail(ctx, recon.RunOptions{BusinessDate: day, Currency: "NGN"})
	if err != nil {
		t.Fatalf("RunRail: %v", err)
	}
	if run.Matched != 1 || run.Unexplained != 0 {
		t.Fatalf("run = %+v", run)
	}

	// Disagreement: a critical break, with the difference as its amount.
	svc.WithRail(fakeCycle{net: 10_000}, fakeLedger{net: -9_500})
	run, err = svc.RunRail(ctx, recon.RunOptions{BusinessDate: day, Currency: "NGN"})
	if err != nil {
		t.Fatalf("RunRail: %v", err)
	}
	if run.Unexplained != 1 {
		t.Fatalf("unexplained = %d, want 1", run.Unexplained)
	}
	breaks, err := store.Breaks(ctx, "open", "", 10)
	if err != nil {
		t.Fatalf("Breaks: %v", err)
	}
	if len(breaks) != 1 || breaks[0].Kind != recon.RailSettlementMismatch {
		t.Fatalf("breaks = %+v", breaks)
	}
	if breaks[0].Severity != "critical" {
		t.Fatalf("severity = %q, want critical", breaks[0].Severity)
	}
	if breaks[0].AmountMinor != 500 {
		t.Fatalf("amount = %d, want the 500 difference", breaks[0].AmountMinor)
	}
}

// cycleBook is the transfer service's list of cycles, one per day.
type cycleBook []recon.Cycle

func (b cycleBook) Cycle(_ context.Context, day time.Time, currency string) (recon.Cycle, error) {
	for _, c := range b {
		if c.BusinessDate.Equal(day) && c.Currency == currency {
			return c, nil
		}
	}
	return recon.Cycle{}, errors.New("no cycle")
}

func (b cycleBook) ClosedSince(_ context.Context, since time.Time) (out []recon.Cycle, _ error) {
	for _, c := range b {
		if !c.ClosedAt.Before(since) {
			out = append(out, c)
		}
	}
	return out, nil
}

type brokenLedger struct{}

func (brokenLedger) RailNet(context.Context, time.Time, string) (int64, error) {
	return 0, errors.New("the wallet is down")
}

// TestADayIsReconciledAgainWhenItsCycleChanges, once for each closing: a day
// that was clean opens a break if what arrived later does not match the ledger.
func TestADayIsReconciledAgainWhenItsCycleChanges(t *testing.T) {
	svc, store, _ := setup(t, nil, nil)
	ctx := context.Background()
	now := time.Now().UTC()
	today := now.Truncate(24 * time.Hour)
	yesterday := today.AddDate(0, 0, -1)
	book := cycleBook{{BusinessDate: yesterday, Currency: "NGN", NetPositionMinor: 100, ClosedAt: now.Add(-time.Hour)}}
	svc.WithRail(book, fakeLedger{net: -100})
	recheck := func(step string, want int) {
		t.Helper()
		if ran, err := svc.RecheckRail(ctx, "NGN"); err != nil || ran != want {
			t.Fatalf("%s: %d days ran, %v; want %d", step, ran, err, want)
		}
	}
	recheck("never reconciled", 1)
	recheck("already reconciled", 0)

	book[0].ClosedAt, book[0].NetPositionMinor = now.Add(-10*time.Minute), 150
	svc.WithRail(book, brokenLedger{})
	if _, err := svc.RecheckRail(ctx, "NGN"); err == nil {
		t.Fatal("a day that could not be reconciled was reported as done")
	}
	svc.WithRail(book, fakeLedger{net: -100})
	recheck("closed again, after a failed run", 1)
	recheck("reconciled again", 0)
	breaks, err := store.Breaks(ctx, "open", "", 10)
	if err != nil || len(breaks) != 1 || breaks[0].AmountMinor != 50 {
		t.Fatalf("breaks = %+v, %v; want one for the 50 that arrived", breaks, err)
	}

	svc.WithRail(cycleBook{
		{BusinessDate: today, Currency: "NGN", ClosedAt: now.Add(-time.Hour)},                           // still running
		{BusinessDate: yesterday, Currency: "NGN", ClosedAt: now},                                       // may still be moving
		{BusinessDate: yesterday, Currency: "USD", ClosedAt: now.Add(-time.Hour)},                       // another currency
		{BusinessDate: yesterday.AddDate(0, 0, -30), Currency: "NGN", ClosedAt: now.AddDate(0, 0, -29)}, // long done
		{BusinessDate: yesterday.AddDate(0, 0, -1), Currency: "NGN"},                                    // an older transfer service
	}, fakeLedger{})
	recheck("nothing to recheck", 0)
}
