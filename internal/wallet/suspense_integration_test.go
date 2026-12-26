//go:build integration

package wallet_test

import (
	"context"
	"testing"

	"github.com/oklog/ulid/v2"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/donaina/echo/internal/ledger"
	apperr "github.com/donaina/echo/internal/platform/errors"
	"github.com/donaina/echo/internal/wallet"
	"github.com/donaina/echo/internal/wallet/posting"
)

// fromSwitch credits an account as the transfer service does for the switch.
func fromSwitch(s *wallet.Store, account, instruction string) (ledger.Transaction, error) {
	return wallet.NewService(s).CreditFromRail(context.Background(),
		wallet.Actor{Service: "transfer", Scopes: []string{"wallet:internal"}},
		wallet.RailCreditCommand{AccountID: account, AmountMinor: 200, Currency: "NGN",
			Instruction: instruction, FallbackSuspense: true}, "corr")
}

// TestRailMoneyReachesAFrozenAccount: the customer is owed it. It cannot be
// taken out until the account reopens (ADR 0014).
func TestRailMoneyReachesAFrozenAccount(t *testing.T) {
	r := refusedFunding(t)
	ctx := context.Background()
	tx, err := fromSwitch(r.Store, r.alice.ID, "i-frozen")
	if err != nil {
		t.Fatal(err)
	}
	if got := availableOf(t, r.Store, r.alice.ID); got != 1_200 {
		t.Fatalf("available = %d, want 1200", got)
	}
	_, err = r.Withdraw(ctx, asOwner(r.alice), r.alice.ID, 1, "NGN", "", "", "corr")
	refusedWith(t, err, apperr.AccountFrozen)

	// The core still refuses this customer, so the account waits for both.
	second := r.refused(t, tx)
	r.core.OnEnquiry(r.ref, posting.Posted)
	r.core.OnEnquiry(second, posting.Posted)
	for _, ref := range []string{r.ref, second} {
		if _, err := r.settle("ops-a", ref, wallet.OutcomeBooked); err != nil {
			t.Fatalf("settle: %v", err)
		}
	}
	if _, err := r.Withdraw(ctx, asOwner(r.alice), r.alice.ID, 1_200, "NGN", "", "", "corr"); err != nil {
		t.Fatalf("withdraw once reopened: %v", err)
	}
}

// TestRailMoneyWithNoAccountIsInSuspense, whatever is wrong with the number the
// switch gave, and is reported.
func TestRailMoneyWithNoAccountIsInSuspense(t *testing.T) {
	s, pool := setup(t)
	suspense := mustSystemAccount(t, s, ledger.AccountSuspense)
	closed := openAccount(t, s, ledger.AccountWallet, strPtr("user-gone"))
	exec(t, pool, `UPDATE accounts SET status = 'closed' WHERE id = $1`, closed.ID)
	accounts := map[string]string{
		"unknown": ulid.Make().String(), "not one of ours": "0123456789", "closed": closed.ID,
		"the platform's own": mustSystemAccount(t, s, ledger.AccountSettlement).ID,
	}
	for name, account := range accounts {
		if _, err := fromSwitch(s, account, "i-"+name); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	if got := availableOf(t, s, suspense.ID); got != 800 {
		t.Errorf("suspense = %d, want 800", got)
	}
	if err := s.ReportSuspense(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := suspenseGauge(t); got != 4 {
		t.Errorf("reported %v credits, want 4", got)
	}
}

func suspenseGauge(t *testing.T) float64 { // float: not money
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range families {
		if f.GetName() == "echo_suspense_credits_last_day" {
			return f.GetMetric()[0].GetGauge().GetValue()
		}
	}
	t.Fatal("echo_suspense_credits_last_day is not served")
	return 0
}
