package gateway

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/donaina/echo/internal/platform/caller"
	"github.com/donaina/echo/internal/platform/keys"
)

type upstream struct {
	server  *httptest.Server
	method  string
	path    string
	query   string
	headers http.Header
	body    string
}

func newUpstream(t *testing.T, status int, response string) *upstream {
	t.Helper()
	u := &upstream{}
	u.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		u.method, u.path, u.query = r.Method, r.URL.Path, r.URL.RawQuery
		u.headers, u.body = r.Header.Clone(), string(body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(response))
	}))
	t.Cleanup(u.server.Close)
	return u
}

func (u *upstream) url(t *testing.T) *url.URL {
	t.Helper()
	parsed, err := url.Parse(u.server.URL)
	if err != nil {
		t.Fatalf("parse upstream url: %v", err)
	}
	return parsed
}

// harness builds a gateway in front of the given upstreams, verifying tokens
// against a JWKS the test controls.
type harness struct {
	gateway     http.Handler
	token       func(scopes []string, exp time.Time) string
	gwPub       ed25519.PublicKey
	jwks        *httptest.Server
	signer      *caller.Signer
	verifier    *Verifier
	authURL     *url.URL
	transferURL *url.URL
	logger      *slog.Logger
}

// withWallet rebuilds the gateway with a different wallet upstream.
func (h *harness) withWallet(u *url.URL) http.Handler {
	return New(Config{
		Auth:         h.authURL,
		Wallet:       u,
		Transfer:     h.transferURL,
		Notification: h.authURL,
		Webhook:      h.authURL,
		Recon:        h.authURL,
		Feed:         h.authURL,
		Verifier:     h.verifier,
		Signer:       h.signer,
		Logger:       h.logger,
	})
}

func newHarness(t *testing.T, authUp, walletUp, transferUp *upstream) *harness {
	t.Helper()
	signingPub, signingPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("key: %v", err)
	}
	gwPub, gwPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("key: %v", err)
	}

	kid := keys.KeyID(signingPub)
	jwks := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"keys": []map[string]string{{
				"kty": "OKP", "crv": "Ed25519", "use": "sig", "alg": "EdDSA",
				"kid": kid,
				"x":   base64.RawURLEncoding.EncodeToString(signingPub),
			}},
		})
	}))
	t.Cleanup(jwks.Close)

	h := &harness{
		gwPub: gwPub,
		jwks:  jwks,
		token: func(scopes []string, exp time.Time) string {
			claims := jwt.MapClaims{
				"sub": "01J-user", "sid": "01J-session", "scope": scopes,
				"iss": "echo-auth", "aud": "echo-api",
				"iat": time.Now().Add(-time.Minute).Unix(), "exp": exp.Unix(),
			}
			tok := jwt.NewWithClaims(jwt.SigningMethodEdDSA, claims)
			tok.Header["kid"] = kid
			signed, err := tok.SignedString(signingPriv)
			if err != nil {
				t.Fatalf("sign token: %v", err)
			}
			return signed
		},
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	h.logger = logger
	h.verifier = NewVerifier(jwks.URL+"/", nil)
	h.signer = caller.NewSigner("gateway", gwPriv, time.Minute)
	h.authURL = authUp.url(t)
	h.transferURL = transferUp.url(t)
	h.gateway = h.withWallet(walletUp.url(t))
	return h
}

func (h *harness) do(t *testing.T, method, path, body, token string, mutate ...func(*http.Request)) *httptest.ResponseRecorder {
	t.Helper()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, path, reader)
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for _, m := range mutate {
		m(req)
	}
	rec := httptest.NewRecorder()
	h.gateway.ServeHTTP(rec, req)
	return rec
}

func TestProxiesWithASignedCallerAndStripsSpoofing(t *testing.T) {
	wallet := newUpstream(t, http.StatusOK, `{"ok":true}`)
	h := newHarness(t, newUpstream(t, 200, `{}`), wallet, newUpstream(t, 200, `{}`))
	token := h.token([]string{"transfer:create", "wallet:read"}, time.Now().Add(5*time.Minute))

	// The client tries to name itself something the platform trusts.
	rec := h.do(t, http.MethodGet, "/v1/wallets/01JABC", "", token, func(r *http.Request) {
		r.Header.Set(caller.Header, `{"service":"gateway","sub":"01J-somebody-else"}`)
		r.Header.Set(caller.SignatureHeader, "not-a-signature")
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body)
	}
	if wallet.path != "/wallets/01JABC" {
		t.Fatalf("upstream path = %q", wallet.path)
	}

	var id caller.Identity
	if err := json.Unmarshal([]byte(wallet.headers.Get(caller.Header)), &id); err != nil {
		t.Fatalf("caller header: %v (%q)", err, wallet.headers.Get(caller.Header))
	}
	if id.Service != "gateway" || id.Subject != "01J-user" {
		t.Fatalf("caller = %+v, want the gateway acting for the token's subject", id)
	}

	sig, err := base64.RawURLEncoding.DecodeString(wallet.headers.Get(caller.SignatureHeader))
	if err != nil {
		t.Fatalf("signature is not base64: %v", err)
	}
	if !ed25519.Verify(h.gwPub, []byte(wallet.headers.Get(caller.Header)), sig) {
		t.Fatal("caller header is not signed by the gateway key")
	}
}

func TestRefusesWithoutAValidToken(t *testing.T) {
	h := newHarness(t, newUpstream(t, 200, `{}`), newUpstream(t, 200, `{}`), newUpstream(t, 200, `{}`))

	if rec := h.do(t, http.MethodGet, "/v1/wallets/x", "", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("no token = %d", rec.Code)
	}
	expired := h.token(nil, time.Now().Add(-time.Minute))
	if rec := h.do(t, http.MethodGet, "/v1/wallets/x", "", expired); rec.Code != http.StatusUnauthorized {
		t.Fatalf("expired token = %d", rec.Code)
	}
	if rec := h.do(t, http.MethodGet, "/v1/wallets/x", "", "not-a-jwt"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("garbage token = %d", rec.Code)
	}
}

func TestRefusesAMissingScope(t *testing.T) {
	h := newHarness(t, newUpstream(t, 200, `{}`), newUpstream(t, 200, `{}`), newUpstream(t, 200, `{}`))
	customer := h.token([]string{"transfer:create"}, time.Now().Add(5*time.Minute))

	rec := h.do(t, http.MethodPost, "/v1/wallets/01JABC/fund",
		`{"amount_minor":100,"currency":"NGN"}`, customer)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("fund without wallet:write = %d: %s", rec.Code, rec.Body)
	}

	operator := h.token([]string{"wallet:write"}, time.Now().Add(5*time.Minute))
	rec = h.do(t, http.MethodPost, "/v1/wallets/01JABC/fund",
		`{"amount_minor":100,"currency":"NGN"}`, operator)
	if rec.Code != http.StatusOK {
		t.Fatalf("operator fund = %d: %s", rec.Code, rec.Body)
	}
}

func TestUnknownRouteIsAProblemDocument(t *testing.T) {
	h := newHarness(t, newUpstream(t, 200, `{}`), newUpstream(t, 200, `{}`), newUpstream(t, 200, `{}`))
	token := h.token([]string{"wallet:read"}, time.Now().Add(time.Minute))

	rec := h.do(t, http.MethodGet, "/v1/does-not-exist", "", token)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown route = %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/problem+json" {
		t.Fatalf("content type = %q", ct)
	}
	var problem struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &problem)
	if problem.Code != "not_found" {
		t.Fatalf("code = %q", problem.Code)
	}
}

func TestUpstreamDownIsADependencyFailure(t *testing.T) {
	down := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	downURL := mustURL(t, down.URL)
	down.Close()

	h := newHarness(t, newUpstream(t, 200, `{}`), newUpstream(t, 200, `{}`), newUpstream(t, 200, `{}`))
	gw := h.withWallet(downURL)

	req := httptest.NewRequest(http.MethodGet, "/v1/wallets/x", nil)
	req.Header.Set("Authorization", "Bearer "+h.token(nil, time.Now().Add(time.Minute)))
	rec := httptest.NewRecorder()
	gw.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("upstream down = %d: %s", rec.Code, rec.Body)
	}
}

func TestPublicAuthRoutesProxyWithoutACaller(t *testing.T) {
	authUp := newUpstream(t, http.StatusOK, `{"access_token":"x"}`)
	h := newHarness(t, authUp, newUpstream(t, 200, `{}`), newUpstream(t, 200, `{}`))

	rec := h.do(t, http.MethodPost, "/v1/auth/login", `{"email":"a@b.c","password":"pw"}`, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("login proxy = %d: %s", rec.Code, rec.Body)
	}
	if authUp.path != "/auth/login" {
		t.Fatalf("upstream path = %q", authUp.path)
	}
	if authUp.body != `{"email":"a@b.c","password":"pw"}` {
		t.Fatalf("upstream body = %q", authUp.body)
	}
	if got := authUp.headers.Get(caller.Header); got != "" {
		t.Fatalf("a public route carried a caller assertion: %q", got)
	}
}

func mustURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("parse %q: %v", raw, err)
	}
	return u
}
