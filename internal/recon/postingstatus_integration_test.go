//go:build integration

package recon_test

import (
	"context"
	"testing"
	"time"

	"github.com/donaina/echo/internal/recon"
)

func withStatus(p recon.Payment, status string) recon.Payment {
	p.Status = status
	return p
}

func breakKinds(t *testing.T, store *recon.Store) map[string]string {
	t.Helper()
	breaks, err := store.Breaks(context.Background(), "", "", 100)
	if err != nil {
		t.Fatalf("Breaks: %v", err)
	}
	out := map[string]string{}
	for _, b := range breaks {
		out[b.ReferenceNumber] = b.Kind + "/" + b.Severity
	}
	return out
}

// TestRejectedAndStalePostingsOpenBreaks: a posting the core refused is money
// the ledger has and the core does not, and one the core never answered is a
// question nobody is asking. Both are breaks; neither is "not yet acknowledged".
func TestRejectedAndStalePostingsOpenBreaks(t *testing.T) {
	payments := []recon.Payment{
		posting("ECHO-1", 1_000),
		withStatus(posting("ECHO-R", 1_500), "rejected"),
		withStatus(posting("ECHO-RR", 1_600), "resolved-rejected"),
		withStatus(posting("ECHO-U", 1_700), "unknown"),
		withStatus(posting("ECHO-P", 1_800), "pending"),
		withStatus(posting("ECHO-B", 1_900), "blocked"),
	}
	core := []recon.CoreEntry{{ReferenceNumber: "ECHO-1", AmountMinor: 1_000, Currency: "NGN"}}
	svc, store, _ := setup(t, payments, core)

	run, err := svc.Run(context.Background(), recon.RunOptions{Kind: "core-daily", BusinessDate: day, Currency: "NGN"})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	want := map[string]string{
		"ECHO-R":  "posting-rejected/critical",
		"ECHO-RR": "posting-rejected/critical",
		"ECHO-U":  "unknown-stale/high",
	}
	got := breakKinds(t, store)
	for ref, kind := range want {
		if got[ref] != kind {
			t.Errorf("%s: break %q, want %q", ref, got[ref], kind)
		}
	}
	for _, ref := range []string{"ECHO-1", "ECHO-P", "ECHO-B"} {
		if got[ref] != "" {
			t.Errorf("%s: unexpected break %q", ref, got[ref])
		}
	}
	if run.Unexplained != 3 {
		t.Errorf("unexplained = %d, want 3", run.Unexplained)
	}
}

// TestIntradayRunFlagsRejectionsNotUnknowns: a rejection is critical whatever
// its amount, so the intraday run opens it at once. A posting unknown today is
// still being asked about; only a past business date makes it stale.
func TestIntradayRunFlagsRejectionsNotUnknowns(t *testing.T) {
	payments := []recon.Payment{
		withStatus(posting("ECHO-R", 100), "rejected"),
		withStatus(posting("ECHO-U", 50_000), "unknown"),
	}
	svc, store, _ := setup(t, payments, nil)

	today := time.Now().UTC().Truncate(24 * time.Hour)
	if _, err := svc.Run(context.Background(), recon.RunOptions{
		Kind: "core-intraday", BusinessDate: today, Currency: "NGN", MinAmount: 10_000,
	}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	got := breakKinds(t, store)
	if got["ECHO-R"] != "posting-rejected/critical" {
		t.Errorf("rejection below the threshold: break %q", got["ECHO-R"])
	}
	if got["ECHO-U"] != "" {
		t.Errorf("unknown today: break %q, want none yet", got["ECHO-U"])
	}
}

// TestRunFailsWhenABreakCannotBeOpened: a disagreement the run could not
// record is not a clean run.
func TestRunFailsWhenABreakCannotBeOpened(t *testing.T) {
	svc, _, pool := setup(t, []recon.Payment{posting("ECHO-2", 2_000)}, nil)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `ALTER TABLE breaks ADD CONSTRAINT refuse CHECK (false) NOT VALID`); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Run(ctx, recon.RunOptions{BusinessDate: day, Currency: "NGN"}); err == nil {
		t.Fatal("the run succeeded without recording its break")
	}
	var status string
	if err := pool.QueryRow(ctx, `SELECT status FROM recon_runs`).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "failed" {
		t.Fatalf("run status = %q, want failed", status)
	}
}

// TestMockCoreReportsOnlyWhatItBooked: a posting still waiting, or canceled,
// is not on the core's statement, so a local run opens no break for it.
func TestMockCoreReportsOnlyWhatItBooked(t *testing.T) {
	src := fakePayments{
		withStatus(posting("ECHO-OK", 1), "posted"), withStatus(posting("ECHO-RP", 1), "resolved-posted"),
		withStatus(posting("ECHO-B", 1), "blocked"), withStatus(posting("ECHO-C", 1), "canceled"),
		withStatus(posting("ECHO-R", 1), "rejected"),
	}
	got, err := recon.NewMockStatement(src).Day(context.Background(), day, "NGN")
	if err != nil || len(got) != 2 {
		t.Errorf("statement = %+v, %v; want the two booked postings", got, err)
	}
}
