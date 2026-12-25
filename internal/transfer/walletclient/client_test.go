package walletclient_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	stderrors "errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/donaina/echo/internal/platform/caller"
	"github.com/donaina/echo/internal/transfer"
	"github.com/donaina/echo/internal/transfer/walletclient"
)

func TestClientMapsWalletResponses(t *testing.T) {
	var assertion string
	var captureBody map[string]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertion = r.Header.Get(caller.Header)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/holds":
			var body struct {
				HoldID string `json:"hold_id"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body.HoldID == "bad" {
				w.WriteHeader(http.StatusUnprocessableEntity)
				_, _ = w.Write([]byte(`{"code":"insufficient_funds","detail":"no"}`))
				return
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":"` + body.HoldID + `"}`))
		case "/holds/h/commit":
			_, _ = w.Write([]byte(`{"id":"h","status":"open"}`))
		case "/holds/done/commit":
			_, _ = w.Write([]byte(`{"id":"done","status":"captured"}`))
		case "/holds/lapsed/commit":
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"code":"conflict","detail":"hold is expired, not open"}`))
		case "/holds/oldwallet/commit":
			http.NotFound(w, r)
		case "/holds/h/capture":
			_ = json.NewDecoder(r.Body).Decode(&captureBody)
			_, _ = w.Write([]byte(`{"hold":{"id":"h"},"transaction":{"transaction_id":"tx-1"}}`))
		case "/transactions/tx-1/reverse":
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"code":"conflict","detail":"already reversed"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"code":"account_not_found","detail":"no"}`))
		}
	}))
	defer srv.Close()

	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("key: %v", err)
	}
	signer := caller.NewSigner("transfer", priv, time.Minute)
	c, err := walletclient.New(srv.URL, signer)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx := caller.WithIdentity(context.Background(), caller.Identity{Subject: "01J-user"})

	if err := c.Hold(ctx, "h", "acct", 100, "NGN", "ref", time.Minute); err != nil {
		t.Fatalf("Hold: %v", err)
	}
	var got caller.Identity
	if err := json.Unmarshal([]byte(assertion), &got); err != nil {
		t.Fatalf("caller header is not JSON: %v", err)
	}
	if got.Service != "transfer" || got.Subject != "01J-user" {
		t.Fatalf("caller = %+v, want the transfer service acting for 01J-user", got)
	}
	_ = base64.RawURLEncoding

	for id, want := range map[string]bool{"h": false, "done": true} {
		if captured, err := c.Commit(ctx, id); err != nil || captured != want {
			t.Fatalf("Commit(%s) = %v, %v; want %v", id, captured, err, want)
		}
	}
	var refused *transfer.Rejection
	if _, err := c.Commit(ctx, "lapsed"); !stderrors.As(err, &refused) || refused.Code != "conflict" {
		t.Fatalf("Commit of a lapsed hold = %v, want a conflict rejection", err)
	}
	// A wallet that does not know the route has not refused anything: the
	// saga waits for the right wallet rather than failing the transfer.
	if _, err := c.Commit(ctx, "oldwallet"); err == nil || stderrors.As(err, new(*transfer.Rejection)) {
		t.Fatalf("Commit at an old wallet = %v, want a retryable error", err)
	}

	tx, err := c.Capture(ctx, "h", "rail", time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC))
	if err != nil || tx != "tx-1" {
		t.Fatalf("Capture = %q, %v", tx, err)
	}
	if captureBody["destination"] != "rail" || captureBody["value_date"] != "2026-12-21" {
		t.Fatalf("capture sent %v", captureBody)
	}

	// An already-reversed transaction is success: the wallet's reversal is
	// idempotent by the original's unique link.
	if err := c.Reverse(ctx, "tx-1", "destination rejected"); err != nil {
		t.Fatalf("Reverse: %v", err)
	}

	err = c.Hold(ctx, "bad", "acct", 100, "NGN", "ref", time.Minute)
	var rej *transfer.Rejection
	if !stderrors.As(err, &rej) || rej.Code != "insufficient_funds" {
		t.Fatalf("rejection = %#v, want insufficient_funds", err)
	}
}

func TestNewRejectsAnInvalidURL(t *testing.T) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("key: %v", err)
	}
	if _, err := walletclient.New("not-a-url", caller.NewSigner("transfer", priv, time.Minute)); err == nil {
		t.Fatal("accepted an invalid URL")
	}
}

// TestRailCreditNamesItsDay: the wallet dates the credit by what it is sent.
func TestRailCreditNamesItsDay(t *testing.T) {
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&body)
		_, _ = w.Write([]byte(`{"credited_account_id":"acct"}`))
	}))
	defer srv.Close()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	c, err := walletclient.New(srv.URL, caller.NewSigner("transfer", priv, time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.RailCredit(context.Background(), "acct", 5, "NGN", "i-1", "ref", true,
		time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	if body["value_date"] != "2026-12-24" {
		t.Fatalf("sent %v", body)
	}
}
