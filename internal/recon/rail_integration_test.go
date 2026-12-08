//go:build integration

package recon_test

import (
	"context"
	"testing"
	"time"

	"github.com/donaina/echo/internal/recon"
)

type fakeCycle struct{ net int64 }

func (f fakeCycle) Cycle(context.Context, time.Time, string) (recon.Cycle, error) {
	return recon.Cycle{NetPositionMinor: f.net}, nil
}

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
