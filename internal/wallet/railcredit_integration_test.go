//go:build integration

package wallet_test

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/donaina/echo/internal/ledger"
	"github.com/donaina/echo/internal/wallet"
)

// TestRailCreditIsBookedOnce: the idempotency key expires after a day, and the
// switch can deliver an instruction again after that. The ledger itself keeps
// one credit per instruction, so a late redelivery credits nothing.
func TestRailCreditIsBookedOnce(t *testing.T) {
	srv, store, pool := setupHTTP(t)
	owner := "user-alice"
	alice := openAccount(t, store, ledger.AccountWallet, &owner)
	credit := func(body string) (int, []byte) {
		status, _, raw := callAs(t, srv, http.MethodPost, "/rail/credits", body, trSigner, transferFor(""), withKey("i-late"))
		return status, raw
	}
	body := `{"account_id":"` + alice.ID + `","amount_minor":700,"currency":"NGN","instruction_id":"i-late"}`

	status, first := credit(body)
	if status != http.StatusCreated {
		t.Fatalf("first delivery = %d: %s", status, first)
	}
	exec(t, pool, `DELETE FROM idempotency_keys`) // a day later, the key is gone

	status, again := credit(body)
	if status != http.StatusCreated {
		t.Fatalf("late redelivery = %d: %s", status, again)
	}
	if a, b := decodeMovement(t, first).TransactionID, decodeMovement(t, again).TransactionID; a != b {
		t.Errorf("late redelivery answered transaction %s, want the original %s", b, a)
	}
	if got := getWalletAs(t, srv, alice.ID, customer(owner)).LedgerBalance; got != 700 {
		t.Fatalf("balance = %d, want 700: credited once", got)
	}

	// The same instruction id for a different payment is not a redelivery.
	exec(t, pool, `DELETE FROM idempotency_keys`)
	status, raw := credit(`{"account_id":"` + alice.ID + `","amount_minor":900,"currency":"NGN","instruction_id":"i-late"}`)
	if status != http.StatusConflict {
		t.Fatalf("a different payment under the same instruction = %d: %s", status, raw)
	}
	if got := getWalletAs(t, srv, alice.ID, customer(owner)).LedgerBalance; got != 700 {
		t.Fatalf("balance = %d after a conflicting instruction, want 700", got)
	}
}

// TestConcurrentRailDeliveriesCreditOnce: two deliveries of one instruction
// race past the idempotency layer. The database lets one commit; the other
// answers with the same transaction.
func TestConcurrentRailDeliveriesCreditOnce(t *testing.T) {
	s, pool := setup(t)
	owner := "user-alice"
	alice := openAccount(t, s, ledger.AccountWallet, &owner)
	transfer := wallet.Actor{Service: "transfer", Scopes: []string{"wallet:internal"}}

	const n = 8
	ids := make([]string, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			tx, err := s.CreditFromRail(context.Background(), transfer, alice.ID, 500, "NGN", "i-race", "", "corr", time.Time{})
			ids[i], errs[i] = tx.ID, err
		}()
	}
	wg.Wait()
	for i := range n {
		if errs[i] != nil {
			t.Fatalf("delivery %d: %v", i, errs[i])
		}
		if ids[i] != ids[0] {
			t.Fatalf("delivery %d answered %s, delivery 0 answered %s", i, ids[i], ids[0])
		}
	}
	if got := fullBalance(t, pool, alice.ID); got != 500 {
		t.Fatalf("balance = %d, want 500: credited once", got)
	}
}

// TestRailCreditBelongsToItsSettlementDate: the ledger counts an inbound credit
// on the day the switch settles it, which can be yesterday, or tomorrow where
// the switch's day starts before ours. The core is told the day it was booked.
func TestRailCreditBelongsToItsSettlementDate(t *testing.T) {
	srv, store, _ := setupHTTP(t)
	ctx := context.Background()
	alice := openAccount(t, store, ledger.AccountWallet, strPtr("user-alice"))
	today := time.Now().UTC().Truncate(24 * time.Hour)
	credit := func(id, amount, date string) (int, []byte) {
		status, _, raw := callAs(t, srv, http.MethodPost, "/rail/credits",
			`{"account_id":"`+alice.ID+`","amount_minor":`+amount+`,"currency":"NGN","instruction_id":"`+id+`","value_date":"`+date+`"}`,
			trSigner, transferFor(""), withKey(id))
		return status, raw
	}
	for _, c := range []struct {
		id, amount string
		days       int
		want       int64
	}{{"i-yesterday", "300", -1, -300}, {"i-today", "20", 0, -20}, {"i-tomorrow", "1", 1, -1}} {
		day := today.AddDate(0, 0, c.days)
		status, raw := credit(c.id, c.amount, day.Format(time.DateOnly))
		if status != http.StatusCreated {
			t.Fatalf("%s = %d: %s", c.id, status, raw)
		}
		p := postingFor(t, store, decodeMovement(t, raw).TransactionID)
		if p.ValueDate.Before(today) || p.ValueDate.After(time.Now()) {
			t.Errorf("%s posted for %s, want the day it was booked", c.id, p.ValueDate)
		}
		if got, err := store.RailNetBetween(ctx, day, day.AddDate(0, 0, 1), "NGN"); err != nil || got != c.want {
			t.Errorf("rail net for %s = %d, %v; want %d", c.id, got, err, c.want)
		}
	}
	for _, date := range []string{today.AddDate(0, 0, 2).Format(time.DateOnly), "yesterday"} {
		if status, raw := credit("i-bad-"+date, "5", date); status < 400 || status >= 500 {
			t.Errorf("credit dated %s = %d: %s", date, status, raw)
		}
	}
}
