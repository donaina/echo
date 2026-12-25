//go:build integration

package recon_test

import (
	"context"
	"maps"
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

func entry(ref string, amount int64) recon.CoreEntry {
	return recon.CoreEntry{ReferenceNumber: ref, AmountMinor: amount, Currency: "NGN"}
}

func wantBreaks(t *testing.T, store *recon.Store, want map[string]string) {
	t.Helper()
	breaks, err := store.Breaks(context.Background(), "", "", 100)
	if err != nil {
		t.Fatal(err)
	}
	if got := breakKinds(t, store); !maps.Equal(got, want) || len(breaks) != len(want) {
		t.Errorf("%d breaks: %v\nwant %v", len(breaks), got, want)
	}
}

// TestBookedBeforeWeRecordedTheAnswer: a booking for a posting the platform
// still has open is that posting's, never one the platform does not have. By a
// past day the missing answer is the break. A wrong amount is one at once.
func TestBookedBeforeWeRecordedTheAnswer(t *testing.T) {
	payments := []recon.Payment{
		withStatus(posting("ECHO-U", 1_000), "unknown"), withStatus(posting("ECHO-P", 1_100), "pending"),
		withStatus(posting("ECHO-B", 1_200), "blocked"), withStatus(posting("ECHO-R", 1_300), "rejected"),
		withStatus(posting("ECHO-A", 1_400), "pending"), withStatus(posting("ECHO-C", 1_500), "canceled"),
	}
	core := []recon.CoreEntry{entry("ECHO-U", 1_000), entry("ECHO-P", 1_100), entry("ECHO-B", 1_200),
		entry("ECHO-R", 1_300), entry("ECHO-A", 9_999), entry("ECHO-C", 1_500)}
	today := map[string]string{
		"ECHO-R": "posting-rejected/critical", "ECHO-A": "amount-mismatch/critical",
		"ECHO-C": "missing-in-payments/high",
	}
	past := maps.Clone(today)
	for _, ref := range []string{"ECHO-U", "ECHO-P", "ECHO-B"} {
		past[ref] = "unknown-stale/high"
	}
	for _, c := range []struct {
		on   time.Time
		want map[string]string
	}{{time.Now().UTC().Truncate(24 * time.Hour), today}, {day.AddDate(-1, 0, 0), past}} {
		svc, store, _ := setup(t, payments, core)
		run, err := svc.Run(context.Background(), recon.RunOptions{BusinessDate: c.on, Currency: "NGN"})
		if err != nil {
			t.Fatal(err)
		}
		wantBreaks(t, store, c.want)
		if int(run.Unexplained) != len(c.want) {
			t.Errorf("unexplained = %d, want %d", run.Unexplained, len(c.want))
		}
	}
}

// TestIntradayRunIgnoresSmallBookings on both sides, and still sees a small
// posting the core booked as a large one, or a large booking nobody made.
func TestIntradayRunIgnoresSmallBookings(t *testing.T) {
	svc, store, _ := setup(t,
		[]recon.Payment{posting("ECHO-S", 100), posting("ECHO-L", 50_000), posting("ECHO-X", 200), posting("ECHO-M", 300)},
		[]recon.CoreEntry{entry("ECHO-S", 100), entry("ECHO-L", 50_000), entry("ECHO-X", 20_000),
			entry("OTHER-S", 5), entry("OTHER-L", 60_000)})
	run, err := svc.Run(context.Background(), recon.RunOptions{
		Kind: "core-intraday", BusinessDate: day, Currency: "NGN", MinAmount: 10_000})
	if err != nil {
		t.Fatal(err)
	}
	wantBreaks(t, store, map[string]string{
		"ECHO-X": "amount-mismatch/critical", "OTHER-L": "missing-in-payments/high"})
	if run.Matched != 1 {
		t.Errorf("matched = %d, want only the large one", run.Matched)
	}
}

// growingPayments has one more posting each time it is read.
type growingPayments struct {
	all   []recon.Payment
	reads int
}

func (g *growingPayments) Between(context.Context, time.Time, time.Time, string) ([]recon.Payment, error) {
	g.reads++
	return g.all[:min(g.reads, len(g.all))], nil
}

// TestPostedWhileReconciling: a posting made between reading the postings and
// reading the statement is not a booking the platform does not have.
func TestPostedWhileReconciling(t *testing.T) {
	_, store, _ := setup(t, nil, nil)
	svc := recon.NewService(store, &growingPayments{all: []recon.Payment{posting("ECHO-1", 10), posting("ECHO-2", 20)}},
		fakeStatement{entry("ECHO-1", 10), entry("ECHO-2", 20), entry("OTHER", 30)})
	if _, err := svc.Run(context.Background(), recon.RunOptions{BusinessDate: day, Currency: "NGN"}); err != nil {
		t.Fatal(err)
	}
	wantBreaks(t, store, map[string]string{"OTHER": "missing-in-payments/high"})
}
