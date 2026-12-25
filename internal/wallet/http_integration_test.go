//go:build integration

package wallet_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/oklog/ulid/v2"

	"github.com/donaina/echo/internal/ledger"
	"github.com/donaina/echo/internal/platform/caller"
	"github.com/donaina/echo/internal/platform/idempotency"
	"github.com/donaina/echo/internal/wallet"
)

var (
	keysOnce sync.Once
	gwSigner *caller.Signer
	trSigner *caller.Signer
	trPriv   ed25519.PrivateKey
	verifier *caller.Verifier
)

// identity presets: who is calling, as whom.
func customer(subject string) caller.Identity {
	return caller.Identity{Subject: subject, Scopes: []string{"transfer:create"}}
}

func ops() caller.Identity {
	return caller.Identity{Subject: "ops-user",
		Scopes: []string{"wallet:read", "wallet:write", "transfer:create", "transfer:read"}}
}

func transferFor(subject string) caller.Identity {
	return caller.Identity{Subject: subject, Scopes: []string{"wallet:internal"}}
}

func setupHTTP(t *testing.T) (*httptest.Server, *wallet.Store, *pgxpool.Pool) {
	t.Helper()
	store, pool := setup(t)
	return serve(t, wallet.NewService(store), pool), store, pool
}

// serve runs the wallet's handler over svc.
func serve(t *testing.T, svc *wallet.Service, pool *pgxpool.Pool) *httptest.Server {
	t.Helper()
	keysOnce.Do(func() {
		gwPub, gwPriv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			panic(err)
		}
		trPub, trPrivKey, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			panic(err)
		}
		gwSigner = caller.NewSigner("gateway", gwPriv, time.Minute)
		trSigner = caller.NewSigner("transfer", trPrivKey, time.Minute)
		trPriv = trPrivKey
		verifier = caller.NewVerifier(map[string]ed25519.PublicKey{
			"gateway":  gwPub,
			"transfer": trPub,
		})
	})

	idem := idempotency.NewMiddleware(idempotency.NewStore(pool), nil)
	srv := httptest.NewServer(wallet.NewHandler(svc, verifier, idem))
	t.Cleanup(srv.Close)
	return srv
}

// call sends a request as the gateway acting for a customer.
func call(t *testing.T, srv *httptest.Server, method, path, body string, mutate ...func(*http.Request)) (int, []byte) {
	t.Helper()
	status, _, b := callAs(t, srv, method, path, body, gwSigner, customer("test-user"), mutate...)
	return status, b
}

// callAs signs the request with signer, asserting id.
func callAs(t *testing.T, srv *httptest.Server, method, path, body string,
	signer *caller.Signer, id caller.Identity, mutate ...func(*http.Request)) (int, http.Header, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Correlation-Id", "corr-"+ulid.Make().String())
	req.Header.Set("Idempotency-Key", "test-"+ulid.Make().String())
	if signer != nil {
		if err := signer.SetHeaders(req, id); err != nil {
			t.Fatalf("sign request: %v", err)
		}
	}
	for _, m := range mutate {
		m(req)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	return resp.StatusCode, resp.Header, b
}

type problemBody struct {
	Code   string         `json:"code"`
	Status int            `json:"status"`
	Meta   map[string]any `json:"meta"`
}

type walletBody struct {
	ID               string `json:"id"`
	Status           string `json:"status"`
	Currency         string `json:"currency"`
	LedgerBalance    int64  `json:"ledger_balance"`
	AvailableBalance int64  `json:"available_balance"`
	OpenHolds        int64  `json:"open_holds"`
}

type movementBody struct {
	TransactionID string `json:"transaction_id"`
	Status        string `json:"status"`
	OperationType string `json:"operation_type"`
	AmountMinor   int64  `json:"amount_minor"`
	Currency      string `json:"currency"`
}

type entriesBody struct {
	Items []struct {
		ID           string    `json:"id"`
		CreatedAt    time.Time `json:"created_at"`
		Counterparty string    `json:"counterparty"`
	} `json:"items"`
	NextCursor string `json:"next_cursor"`
	HasMore    bool   `json:"has_more"`
}

func TestHTTPRequiresACallerIdentity(t *testing.T) {
	srv, store, _ := setupHTTP(t)
	alice := openAccount(t, store, ledger.AccountWallet, strPtr("user-alice"))
	body := `{"amount_minor":100,"currency":"NGN"}`
	path := "/wallets/" + alice.ID + "/fund"

	status, _, raw := callAs(t, srv, http.MethodPost, path, body, nil, caller.Identity{})
	if status != http.StatusUnauthorized {
		t.Fatalf("no assertion = %d, want 401", status)
	}
	if p := decodeProblem(t, raw); p.Code != "unauthenticated" {
		t.Fatalf("code = %q", p.Code)
	}

	// A forged assertion is refused: the header claims the gateway, but the
	// signature was made with the transfer service's key.
	forged, _ := json.Marshal(caller.Identity{
		Service: "gateway", Subject: "user-alice",
		Issued: time.Now().Unix(), Expires: time.Now().Add(time.Minute).Unix(),
	})
	sig := ed25519.Sign(trPriv, forged)
	status, _, _ = callAs(t, srv, http.MethodPost, path, body, nil, caller.Identity{},
		func(r *http.Request) {
			r.Header.Set(caller.Header, string(forged))
			r.Header.Set(caller.SignatureHeader, base64.RawURLEncoding.EncodeToString(sig))
		})
	if status != http.StatusUnauthorized {
		t.Fatalf("forged assertion = %d, want 401", status)
	}
}

func TestHTTPCrossUserAccessIsRefused(t *testing.T) {
	srv, store, pool := setupHTTP(t)
	alice := openAccount(t, store, ledger.AccountWallet, strPtr("user-alice"))
	bob := openAccount(t, store, ledger.AccountWallet, strPtr("user-bob"))
	settlement := mustSystemAccount(t, store, ledger.AccountSettlement)
	fund(t, store, settlement, alice, 1_000)

	// Alice's token reading Bob's wallet.
	status, _, raw := callAs(t, srv, http.MethodGet, "/wallets/"+bob.ID, "", gwSigner, customer("user-alice"))
	if status != http.StatusForbidden {
		t.Fatalf("read another user's wallet = %d: %s", status, raw)
	}

	// Alice's token withdrawing from Bob's wallet: refused, and nothing moved.
	status, _, raw = callAs(t, srv, http.MethodPost, "/wallets/"+bob.ID+"/withdraw",
		`{"amount_minor":100,"currency":"NGN"}`, gwSigner, customer("user-alice"))
	if status != http.StatusForbidden {
		t.Fatalf("withdraw from another user's wallet = %d: %s", status, raw)
	}
	if got := getWalletAs(t, srv, bob.ID, customer("user-bob")).LedgerBalance; got != 0 {
		t.Fatalf("bob's balance changed to %d", got)
	}

	var entries int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM entries`).Scan(&entries); err != nil {
		t.Fatalf("count: %v", err)
	}
	if entries != 2 { // the funding transaction only
		t.Fatalf("entries = %d, want only the funding transaction's two", entries)
	}
}

func TestHTTPFundIsOperatorOnly(t *testing.T) {
	srv, store, _ := setupHTTP(t)
	alice := openAccount(t, store, ledger.AccountWallet, strPtr("user-alice"))

	status, _, raw := callAs(t, srv, http.MethodPost, "/wallets/"+alice.ID+"/fund",
		`{"amount_minor":1000,"currency":"NGN"}`, gwSigner, customer("user-alice"))
	if status != http.StatusForbidden {
		t.Fatalf("customer funding own wallet = %d: %s", status, raw)
	}

	status, _, raw2 := callAs(t, srv, http.MethodPost, "/wallets/"+alice.ID+"/fund",
		`{"amount_minor":1000,"currency":"NGN","reference":"opening"}`, gwSigner, ops())
	if status != http.StatusCreated {
		t.Fatalf("operator funding = %d: %s", status, raw2)
	}
	if m := decodeMovement(t, raw2); m.AmountMinor != 1000 || m.OperationType != "fund-wallet" {
		t.Fatalf("movement = %+v", m)
	}
}

func TestHTTPFundWithdrawAndRead(t *testing.T) {
	srv, store, _ := setupHTTP(t)
	alice := openAccount(t, store, ledger.AccountWallet, strPtr("user-alice"))

	if status, _, raw := callAs(t, srv, http.MethodPost, "/wallets/"+alice.ID+"/fund",
		`{"amount_minor":1000,"currency":"NGN","source_ref":"bank-1"}`, gwSigner, ops()); status != http.StatusCreated {
		t.Fatalf("fund = %d: %s", status, raw)
	}

	view := getWalletAs(t, srv, alice.ID, customer("user-alice"))
	if view.LedgerBalance != 1000 || view.AvailableBalance != 1000 || view.OpenHolds != 0 {
		t.Fatalf("wallet = %+v", view)
	}

	status, _, raw := callAs(t, srv, http.MethodPost, "/wallets/"+alice.ID+"/withdraw",
		`{"amount_minor":400,"currency":"NGN","destination_ref":"bank-2"}`, gwSigner, customer("user-alice"))
	if status != http.StatusCreated {
		t.Fatalf("withdraw = %d: %s", status, raw)
	}
	if got := getWalletAs(t, srv, alice.ID, customer("user-alice")).LedgerBalance; got != 600 {
		t.Fatalf("balance = %d, want 600", got)
	}

	status, _, raw = callAs(t, srv, http.MethodPost, "/wallets/"+alice.ID+"/withdraw",
		`{"amount_minor":100000,"currency":"NGN"}`, gwSigner, customer("user-alice"))
	if status != http.StatusUnprocessableEntity || decodeProblem(t, raw).Code != "insufficient_funds" {
		t.Fatalf("overdraw = %d: %s", status, raw)
	}
	if p := decodeProblem(t, raw); p.Meta["available_minor"] != float64(600) {
		t.Fatalf("meta = %v", p.Meta)
	}

	status, _, _ = callAs(t, srv, http.MethodPost, "/wallets/"+ulid.Make().String()+"/fund",
		`{"amount_minor":100,"currency":"NGN"}`, gwSigner, ops())
	if status != http.StatusNotFound {
		t.Fatalf("unknown wallet = %d, want 404", status)
	}
}

func TestHTTPInternalTransferRules(t *testing.T) {
	srv, store, _ := setupHTTP(t)
	alice := openAccount(t, store, ledger.AccountWallet, strPtr("user-alice"))
	bob := openAccount(t, store, ledger.AccountWallet, strPtr("user-bob"))
	settlement := mustSystemAccount(t, store, ledger.AccountSettlement)
	fund(t, store, settlement, alice, 1_000)

	status, _, raw := callAs(t, srv, http.MethodPost, "/transfers/internal",
		fmt.Sprintf(`{"from_account":%q,"to_account":%q,"amount_minor":300,"currency":"NGN"}`, alice.ID, bob.ID),
		gwSigner, customer("user-alice"))
	if status != http.StatusCreated {
		t.Fatalf("transfer = %d: %s", status, raw)
	}
	if got := getWalletAs(t, srv, alice.ID, customer("user-alice")).LedgerBalance; got != 700 {
		t.Fatalf("alice = %d, want 700", got)
	}
	if got := getWalletAs(t, srv, bob.ID, customer("user-bob")).LedgerBalance; got != 300 {
		t.Fatalf("bob = %d, want 300", got)
	}

	// Bob cannot spend Alice's money.
	status, _, raw = callAs(t, srv, http.MethodPost, "/transfers/internal",
		fmt.Sprintf(`{"from_account":%q,"to_account":%q,"amount_minor":1,"currency":"NGN"}`, alice.ID, bob.ID),
		gwSigner, customer("user-bob"))
	if status != http.StatusForbidden {
		t.Fatalf("transfer from another user's wallet = %d: %s", status, raw)
	}

	status, _, raw = callAs(t, srv, http.MethodPost, "/transfers/internal",
		fmt.Sprintf(`{"from_account":%q,"to_account":%q,"amount_minor":1,"currency":"NGN"}`, alice.ID, alice.ID),
		gwSigner, customer("user-alice"))
	if status != http.StatusUnprocessableEntity || decodeProblem(t, raw).Code != "self_transfer" {
		t.Fatalf("self transfer = %d: %s", status, raw)
	}

	usd, err := ledger.OpenAccount(ledger.NewAccount{
		TenantID: "t_main", OwnerRef: strPtr("user-carol"), Type: ledger.AccountWallet, Currency: "USD",
	})
	if err != nil {
		t.Fatalf("OpenAccount: %v", err)
	}
	usdAccount, err := store.CreateAccount(context.Background(), usd)
	if err != nil {
		t.Fatalf("CreateAccount: %v", err)
	}
	status, _, raw = callAs(t, srv, http.MethodPost, "/transfers/internal",
		fmt.Sprintf(`{"from_account":%q,"to_account":%q,"amount_minor":1,"currency":"NGN"}`, alice.ID, usdAccount.ID),
		gwSigner, customer("user-alice"))
	if status != http.StatusUnprocessableEntity || decodeProblem(t, raw).Code != "currency_mismatch" {
		t.Fatalf("currency mismatch = %d: %s", status, raw)
	}

	status, _, raw = callAs(t, srv, http.MethodPost, "/transfers/internal",
		fmt.Sprintf(`{"from_account":%q,"to_account":%q,"amount_minor":999999,"currency":"NGN"}`, alice.ID, bob.ID),
		gwSigner, customer("user-alice"))
	if status != http.StatusUnprocessableEntity || decodeProblem(t, raw).Code != "insufficient_funds" {
		t.Fatalf("overdraw = %d: %s", status, raw)
	}
}

func TestHTTPFrozenWallet(t *testing.T) {
	srv, store, pool := setupHTTP(t)
	alice := openAccount(t, store, ledger.AccountWallet, strPtr("user-alice"))
	settlement := mustSystemAccount(t, store, ledger.AccountSettlement)
	fund(t, store, settlement, alice, 1_000)

	if _, err := pool.Exec(context.Background(),
		`UPDATE accounts SET status = 'frozen' WHERE id = $1`, alice.ID); err != nil {
		t.Fatalf("freeze: %v", err)
	}

	status, _, raw := callAs(t, srv, http.MethodPost, "/wallets/"+alice.ID+"/withdraw",
		`{"amount_minor":100,"currency":"NGN"}`, gwSigner, customer("user-alice"))
	if status != http.StatusUnprocessableEntity || decodeProblem(t, raw).Code != "account_frozen" {
		t.Fatalf("withdraw = %d: %s", status, raw)
	}

	status, _, raw = callAs(t, srv, http.MethodPost, "/wallets/"+alice.ID+"/fund",
		`{"amount_minor":100,"currency":"NGN"}`, gwSigner, ops())
	if status != http.StatusCreated {
		t.Fatalf("credit to a frozen wallet = %d: %s", status, raw)
	}
	if got := getWalletAs(t, srv, alice.ID, customer("user-alice")).LedgerBalance; got != 1_100 {
		t.Fatalf("balance = %d, want 1100", got)
	}
}

func TestHTTPHidesSystemAccounts(t *testing.T) {
	srv, store, _ := setupHTTP(t)
	settlement := mustSystemAccount(t, store, ledger.AccountSettlement)

	status, _, raw := callAs(t, srv, http.MethodGet, "/wallets/"+settlement.ID, "", gwSigner, ops())
	if status != http.StatusNotFound || decodeProblem(t, raw).Code != "account_not_found" {
		t.Fatalf("system account = %d: %s", status, raw)
	}

	status, _, _ = callAs(t, srv, http.MethodGet, "/wallets/"+settlement.ID, "", gwSigner, customer("user-alice"))
	if status != http.StatusForbidden {
		t.Fatalf("customer reading a system account = %d, want 403", status)
	}
}

// TestHTTPPaginationWalksIdenticalTimestamps posts five transfers that share
// an occurred_at, then walks them two at a time.
func TestHTTPPaginationWalksIdenticalTimestamps(t *testing.T) {
	srv, store, _ := setupHTTP(t)
	alice := openAccount(t, store, ledger.AccountWallet, strPtr("user-alice"))
	bob := openAccount(t, store, ledger.AccountWallet, strPtr("user-bob"))
	settlement := mustSystemAccount(t, store, ledger.AccountSettlement)

	at := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	opening := postAt(t, store, []ledger.Leg{
		{AccountID: settlement.ID, DeltaMinor: -10_000, Currency: "NGN"},
		{AccountID: alice.ID, DeltaMinor: 10_000, Currency: "NGN"},
	}, ledger.FundWallet, at.Add(-time.Minute))
	for i := 0; i < 5; i++ {
		postAt(t, store, []ledger.Leg{
			{AccountID: alice.ID, DeltaMinor: -10, Currency: "NGN"},
			{AccountID: bob.ID, DeltaMinor: 10, Currency: "NGN"},
		}, ledger.InternalTransfer, at)
	}

	var collected []string
	cursor := ""
	for page := 0; page < 10; page++ {
		path := fmt.Sprintf("/wallets/%s/entries?limit=2", alice.ID)
		if cursor != "" {
			path += "&cursor=" + cursor
		}
		status, _, raw := callAs(t, srv, http.MethodGet, path, "", gwSigner, customer("user-alice"))
		if status != http.StatusOK {
			t.Fatalf("page %d = %d: %s", page, status, raw)
		}
		var body entriesBody
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Fatalf("page %d body: %v", page, err)
		}
		for _, item := range body.Items {
			collected = append(collected, item.ID)
		}
		if !body.HasMore {
			break
		}
		cursor = body.NextCursor
	}

	if len(collected) != 6 {
		t.Fatalf("collected %d entries, want 6", len(collected))
	}
	seen := make(map[string]bool, len(collected))
	for _, id := range collected {
		if seen[id] {
			t.Fatalf("entry %s appeared twice", id)
		}
		seen[id] = true
	}
	if !containsEntry(opening, alice.ID, collected[len(collected)-1]) {
		t.Fatalf("last entry %s is not the opening funding", collected[len(collected)-1])
	}
}

func getWalletAs(t *testing.T, srv *httptest.Server, id string, id2 caller.Identity) walletBody {
	t.Helper()
	status, _, raw := callAs(t, srv, http.MethodGet, "/wallets/"+id, "", gwSigner, id2)
	if status != http.StatusOK {
		t.Fatalf("GET wallet = %d: %s", status, raw)
	}
	var body walletBody
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("wallet body: %v", err)
	}
	return body
}

func decodeProblem(t *testing.T, raw []byte) problemBody {
	t.Helper()
	var p problemBody
	if err := json.Unmarshal(raw, &p); err != nil {
		t.Fatalf("problem body: %v (%s)", err, raw)
	}
	return p
}

func decodeMovement(t *testing.T, raw []byte) movementBody {
	t.Helper()
	var m movementBody
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("movement body: %v (%s)", err, raw)
	}
	return m
}

func postAt(t *testing.T, s *wallet.Store, legs []ledger.Leg, op ledger.OperationType, at time.Time) ledger.Transaction {
	t.Helper()
	tx, err := ledger.Build(legs, ledger.NewTransaction{
		TenantID:      "t_main",
		OperationType: op,
		OccurredAt:    at,
		ValueDate:     at,
		CorrelationID: "corr-" + ulid.Make().String(),
		CreatedBy:     "test",
	})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	if err := s.PostTransaction(context.Background(), tx); err != nil {
		t.Fatalf("PostTransaction: %v", err)
	}
	return tx
}

func containsEntry(tx ledger.Transaction, accountID, entryID string) bool {
	for _, e := range tx.Entries {
		if e.AccountID == accountID && e.ID == entryID {
			return true
		}
	}
	return false
}

func strPtr(s string) *string { return &s }
