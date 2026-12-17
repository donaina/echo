//go:build integration

package wallet_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/donaina/echo/internal/ledger"
	"github.com/donaina/echo/internal/platform/idempotency"
)

func withKey(key string) func(*http.Request) {
	return func(r *http.Request) { r.Header.Set("Idempotency-Key", key) }
}

// nextSecond waits until a fresh caller assertion carries a new timestamp,
// which is what every real retry's assertion does.
func nextSecond() { time.Sleep(1100 * time.Millisecond) }

func exec(t *testing.T, pool *pgxpool.Pool, sql string, args ...any) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

// TestIdempotentReplayAcrossAssertions: a retry is signed again, so its
// assertion has new timestamps. It is still the same caller and the same key.
func TestIdempotentReplayAcrossAssertions(t *testing.T) {
	srv, store, _ := setupHTTP(t)
	owner := "user-alice"
	alice := openAccount(t, store, ledger.AccountWallet, &owner)

	steps := []struct {
		path, body string
		send       func(path, body string) (int, http.Header, []byte)
	}{
		{"/wallets/" + alice.ID + "/fund", `{"amount_minor":1000,"currency":"NGN"}`,
			func(p, b string) (int, http.Header, []byte) {
				return callAs(t, srv, http.MethodPost, p, b, gwSigner, ops(), withKey("k"))
			}},
		{"/wallets/" + alice.ID + "/withdraw", `{"amount_minor":300,"currency":"NGN"}`,
			func(p, b string) (int, http.Header, []byte) {
				return callAs(t, srv, http.MethodPost, p, b, gwSigner, customer(owner), withKey("k"))
			}},
		{"/rail/credits", `{"account_id":"` + alice.ID + `","amount_minor":50,"currency":"NGN","instruction_id":"i-1"}`,
			func(p, b string) (int, http.Header, []byte) {
				return callAs(t, srv, http.MethodPost, p, b, trSigner, transferFor(""), withKey("i-1"))
			}},
	}
	for _, step := range steps {
		status, _, first := step.send(step.path, step.body)
		if status != http.StatusCreated {
			t.Fatalf("%s = %d: %s", step.path, status, first)
		}
		nextSecond()
		status, header, again := step.send(step.path, step.body)
		if status != http.StatusCreated || string(again) != string(first) ||
			header.Get("Idempotent-Replayed") != "true" {
			t.Errorf("%s retry = %d replayed=%q: %s", step.path, status, header.Get("Idempotent-Replayed"), again)
		}
	}
	if got := getWalletAs(t, srv, alice.ID, customer(owner)).LedgerBalance; got != 750 {
		t.Fatalf("balance = %d, want 750: each movement once", got)
	}
}

// TestFailedRequestCanBeRetriedWithItsKey: errors.md tells a client to retry a
// 5xx with the same key, so a failure that moved nothing must not be stored.
func TestFailedRequestCanBeRetriedWithItsKey(t *testing.T) {
	srv, store, pool := setupHTTP(t)
	owner := "user-alice"
	alice := openAccount(t, store, ledger.AccountWallet, &owner)
	send := func() (int, []byte) {
		status, _, body := callAs(t, srv, http.MethodPost, "/wallets/"+alice.ID+"/fund",
			`{"amount_minor":1000,"currency":"NGN"}`, gwSigner, ops(), withKey("k"))
		return status, body
	}

	// The last write of the movement fails, after its entries were written.
	exec(t, pool, `ALTER TABLE postings RENAME TO postings_away`)
	if status, body := send(); status != http.StatusInternalServerError {
		t.Fatalf("broken fund = %d: %s", status, body)
	}
	exec(t, pool, `ALTER TABLE postings_away RENAME TO postings`)

	for range 2 {
		if status, body := send(); status != http.StatusCreated {
			t.Fatalf("retry = %d: %s", status, body)
		}
	}
	if got := getWalletAs(t, srv, alice.ID, customer(owner)).LedgerBalance; got != 1000 {
		t.Fatalf("balance = %d, want 1000", got)
	}
}

// TestCommittedMovementNeverGivesUpItsKey: the money committed but its
// response was lost. However old the key is, nothing may run it again.
func TestCommittedMovementNeverGivesUpItsKey(t *testing.T) {
	srv, store, pool := setupHTTP(t)
	owner := "user-alice"
	alice := openAccount(t, store, ledger.AccountWallet, &owner)
	send := func() (int, []byte) {
		status, _, body := callAs(t, srv, http.MethodPost, "/wallets/"+alice.ID+"/fund",
			`{"amount_minor":1000,"currency":"NGN"}`, gwSigner, ops(), withKey("k"))
		return status, body
	}
	status, body := send()
	if status != http.StatusCreated {
		t.Fatalf("fund = %d: %s", status, body)
	}

	var id, resource string
	if err := pool.QueryRow(context.Background(),
		`SELECT id, coalesce(resource_id, '') FROM idempotency_keys`).Scan(&id, &resource); err != nil {
		t.Fatalf("read key: %v", err)
	}
	if want := decodeMovement(t, body).TransactionID; resource != want {
		t.Fatalf("key names %q, want its transaction %q", resource, want)
	}

	exec(t, pool, `UPDATE idempotency_keys
		SET status = 'in_progress', response_status = NULL, created_at = now() - interval '1 hour'`)
	if err := idempotency.NewStore(pool).Release(context.Background(), id); err != nil {
		t.Fatalf("Release: %v", err)
	}
	if status, body := send(); status != http.StatusConflict || decodeProblem(t, body).Code != "request_in_progress" {
		t.Fatalf("retry = %d: %s", status, body)
	}
	if got := getWalletAs(t, srv, alice.ID, customer(owner)).LedgerBalance; got != 1000 {
		t.Fatalf("balance = %d, want 1000", got)
	}
}

// TestAbandonedKeyIsTakenOver: a process died before its money committed. The
// retry runs, and if the first request was only slow, it can no longer commit.
func TestAbandonedKeyIsTakenOver(t *testing.T) {
	_, store, pool := setupHTTP(t)
	ctx := context.Background()
	owner := "user-alice"
	alice := openAccount(t, store, ledger.AccountWallet, &owner)
	keys := idempotency.NewStore(pool)

	slow, inserted, err := keys.Begin(ctx, "scope", "k", "f", time.Hour)
	if err != nil || !inserted {
		t.Fatalf("first Begin = %v, %v", inserted, err)
	}
	if _, inserted, err = keys.Begin(ctx, "scope", "k", "f", time.Hour); err != nil || inserted {
		t.Fatalf("a running request was taken over: %v, %v", inserted, err)
	}
	exec(t, pool, `UPDATE idempotency_keys SET created_at = now() - interval '1 hour'`)
	retry, inserted, err := keys.Begin(ctx, "scope", "k", "f", time.Hour)
	if err != nil || !inserted {
		t.Fatalf("takeover = %v, %v", inserted, err)
	}

	fundAs := func(rec idempotency.Record) error {
		_, err := store.Fund(idempotency.WithRecord(ctx, rec.ID), operator(), alice.ID, 1000, "NGN", "", "", "corr")
		return err
	}
	if err := fundAs(retry); err != nil {
		t.Fatalf("retry: %v", err)
	}
	if err := fundAs(slow); err == nil {
		t.Fatal("the superseded request also moved money")
	}
	if got := balance(t, store, alice.ID); got != 1000 {
		t.Fatalf("balance = %d, want 1000", got)
	}
}
