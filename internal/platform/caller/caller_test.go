package caller

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func keypair(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("key: %v", err)
	}
	return pub, priv
}

func TestSignedIdentityVerifies(t *testing.T) {
	gwPub, gwPriv := keypair(t)
	signer := NewSigner("gateway", gwPriv, time.Minute)
	verifier := NewVerifier(map[string]ed25519.PublicKey{"gateway": gwPub})

	var got Identity
	handler := verifier.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, _ = From(r.Context())
		w.WriteHeader(http.StatusNoContent)
	}))

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	if err := signer.SetHeaders(req, Identity{Subject: "01J-user", Scopes: []string{"transfer:create"}}); err != nil {
		t.Fatalf("sign: %v", err)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body)
	}
	if got.Service != "gateway" || got.Subject != "01J-user" {
		t.Fatalf("identity = %+v", got)
	}
	if !got.Has("transfer:create") || got.Has("wallet:write") {
		t.Fatalf("scopes = %v", got.Scopes)
	}
}

func TestVerifierRefuses(t *testing.T) {
	gwPub, gwPriv := keypair(t)
	_, otherPriv := keypair(t)
	verifier := NewVerifier(map[string]ed25519.PublicKey{"gateway": gwPub})
	signer := NewSigner("gateway", gwPriv, time.Minute)

	serve := func(req *http.Request) int {
		rec := httptest.NewRecorder()
		verifier.Middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNoContent)
		})).ServeHTTP(rec, req)
		return rec.Code
	}

	// No assertion at all.
	if code := serve(httptest.NewRequest(http.MethodGet, "/", nil)); code != http.StatusUnauthorized {
		t.Fatalf("missing assertion = %d", code)
	}

	// An assertion whose payload was edited after signing.
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	_ = signer.SetHeaders(req, Identity{Subject: "01J-user"})
	var id Identity
	_ = json.Unmarshal([]byte(req.Header.Get(Header)), &id)
	id.Subject = "01J-someone-else"
	edited, _ := json.Marshal(id)
	req.Header.Set(Header, string(edited))
	if code := serve(req); code != http.StatusUnauthorized {
		t.Fatalf("tampered assertion = %d", code)
	}

	// A well-formed assertion signed by a key we do not trust.
	_, _ = gwPub, otherPriv
	forged, _ := json.Marshal(Identity{
		Service: "gateway", Subject: "01J-user",
		Issued: time.Now().Unix(), Expires: time.Now().Add(time.Minute).Unix(),
	})
	req = httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set(Header, string(forged))
	req.Header.Set(SignatureHeader, base64.RawURLEncoding.EncodeToString(ed25519.Sign(otherPriv, forged)))
	if code := serve(req); code != http.StatusUnauthorized {
		t.Fatalf("forged assertion = %d", code)
	}

	// A service we have no key for.
	unknown := NewSigner("wallet", otherPriv, time.Minute)
	req = httptest.NewRequest(http.MethodGet, "/", nil)
	_ = unknown.SetHeaders(req, Identity{Subject: "01J-user"})
	if code := serve(req); code != http.StatusUnauthorized {
		t.Fatalf("untrusted service = %d", code)
	}
}

func TestVerifierRefusesExpired(t *testing.T) {
	pub, priv := keypair(t)
	verifier := NewVerifier(map[string]ed25519.PublicKey{"gateway": pub})
	signer := NewSigner("gateway", priv, time.Second)
	signer.now = func() time.Time { return time.Now().Add(-2 * time.Minute) }

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	_ = signer.SetHeaders(req, Identity{Subject: "01J-user"})

	rec := httptest.NewRecorder()
	verifier.Middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})).ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expired assertion = %d", rec.Code)
	}
}

func TestCorrelation(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	if got := Correlation(req); got != "uncorrelated" {
		t.Fatalf("Correlation = %q", got)
	}
	req.Header.Set("X-Request-Id", "req-1")
	if got := Correlation(req); got != "req-1" {
		t.Fatalf("Correlation = %q", got)
	}
	req.Header.Set("X-Correlation-Id", "corr-1")
	if got := Correlation(req); got != "corr-1" {
		t.Fatalf("Correlation = %q", got)
	}
}
