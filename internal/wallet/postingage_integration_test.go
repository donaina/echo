//go:build integration

package wallet_test

import (
	"context"
	"testing"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/donaina/echo/internal/ledger"
	"github.com/donaina/echo/internal/wallet/posting"
)

func postingAge(t *testing.T, status string) float64 { // float: not money
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range families {
		if f.GetName() != "echo_posting_oldest_seconds" {
			continue
		}
		for _, m := range f.GetMetric() {
			if m.GetLabel()[0].GetValue() == status {
				return m.GetGauge().GetValue()
			}
		}
	}
	t.Fatalf("no age is served for %s postings", status)
	return 0
}

// TestPostingAgeClearsWhenTheCoreAnswers: a posting nobody mapped an account for
// is counted from the moment the money moved, and no longer once it is booked.
func TestPostingAgeClearsWhenTheCoreAnswers(t *testing.T) {
	s, pool := setup(t)
	ctx := context.Background()
	mustSystemAccount(t, s, ledger.AccountSettlement)
	alice := openAccount(t, s, ledger.AccountWallet, strPtr("user-alice"))
	tx, err := s.Fund(ctx, operator(), alice.ID, 1_000, "NGN", "", "ref", "corr")
	if err != nil {
		t.Fatal(err)
	}
	exec(t, pool, `UPDATE postings SET created_at = now() - interval '2 hours' WHERE transaction_id = $1`, tx.ID)
	report := func() {
		t.Helper()
		if err := s.ReportPostings(ctx); err != nil {
			t.Fatal(err)
		}
	}
	report()
	if got := postingAge(t, "blocked"); got < 7_100 || got > 7_500 {
		t.Fatalf("oldest blocked = %vs, want about two hours", got)
	}

	if _, err := s.UpsertMapping(ctx, alice.ID, coreRef, "savings"); err != nil {
		t.Fatal(err)
	}
	forceDue(t, pool, tx.ID)
	if _, err := newWorker(t, s, posting.NewMock()).Once(ctx); err != nil {
		t.Fatal(err)
	}
	report()
	for _, status := range []string{"pending", "unknown", "blocked"} {
		if got := postingAge(t, status); got != 0 {
			t.Errorf("oldest %s = %vs after the core booked it, want 0", status, got)
		}
	}
}
