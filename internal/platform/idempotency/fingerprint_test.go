package idempotency

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/donaina/echo/internal/platform/caller"
)

func TestFingerprintCanonicalisesTheBody(t *testing.T) {
	cases := [][2]string{
		{`{"from":"a","to":"b","amount_minor":1000}`, `{ "amount_minor": 1000, "to": "b", "from": "a" }`},
		{`{"amount":1000}`, `{"amount":1e3}`},
		{`{"amount":1000}`, `{"amount":1000.0}`},
		{`{"a":[1,2],"b":null}`, `{"b":null,"a":[1,2]}`},
	}
	for _, pair := range cases {
		a := Fingerprint("POST", "/wallets/x/fund", []byte(pair[0]))
		b := Fingerprint("POST", "/wallets/x/fund", []byte(pair[1]))
		if a != b {
			t.Errorf("different fingerprints for equivalent bodies:\n%s\n%s", pair[0], pair[1])
		}
	}
}

func TestFingerprintSeparatesDifferentRequests(t *testing.T) {
	base := Fingerprint("POST", "/transfers/internal", []byte(`{"amount_minor":1}`))
	if base == Fingerprint("POST", "/transfers/internal", []byte(`{"amount_minor":2}`)) {
		t.Error("amount change did not change the fingerprint")
	}
	if base == Fingerprint("PUT", "/transfers/internal", []byte(`{"amount_minor":1}`)) {
		t.Error("method did not change the fingerprint")
	}
	if base == Fingerprint("POST", "/transfers/internal/other", []byte(`{"amount_minor":1}`)) {
		t.Error("path did not change the fingerprint")
	}
	if base == Fingerprint("POST", "/transfers/internal", []byte(`{"amount_minor":1,"n":1}`)) {
		t.Error("an added field did not change the fingerprint")
	}
}

func TestFingerprintKeepsArrayOrder(t *testing.T) {
	a := Fingerprint("POST", "/x", []byte(`{"legs":[1,2]}`))
	b := Fingerprint("POST", "/x", []byte(`{"legs":[2,1]}`))
	if a == b {
		t.Fatal("array order was treated as insignificant")
	}
}

// fakeBackend implements Backend in memory for the middleware's unit tests.
type fakeBackend struct {
	mu      sync.Mutex
	records map[string]Record
}

func newFakeBackend() *fakeBackend { return &fakeBackend{records: map[string]Record{}} }

func (f *fakeBackend) Begin(_ context.Context, scope, key, fingerprint string, ttl time.Duration) (Record, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	k := scope + "|" + key
	if rec, ok := f.records[k]; ok {
		return rec, false, nil
	}
	rec := Record{ID: k, Fingerprint: fingerprint, Status: "in_progress", ExpiresAt: time.Now().Add(ttl)}
	f.records[k] = rec
	return rec, true, nil
}

func (f *fakeBackend) Complete(_ context.Context, id string, status int, body []byte, resourceID *string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	rec := f.records[id]
	rec.Status = "completed"
	rec.ResponseStatus = status
	rec.ResponseBody = body
	rec.ResourceID = resourceID
	f.records[id] = rec
	return nil
}

func (f *fakeBackend) Release(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.records, id)
	return nil
}

// as puts a verified identity on req, the way the caller middleware does, and
// an assertion header that differs on every request, the way a real one does.
func as(req *http.Request, service, subject string) *http.Request {
	assertion++
	req.Header.Set(caller.Header, fmt.Sprintf(`{"service":%q,"sub":%q,"iat":%d}`, service, subject, assertion))
	return req.WithContext(caller.WithIdentity(req.Context(),
		caller.Identity{Service: service, Subject: subject, Issued: assertion}))
}

var assertion int64

func TestMiddlewareScopesKeysToThePrincipal(t *testing.T) {
	var calls int
	handler := NewMiddleware(newFakeBackend(), nil).Handler(http.HandlerFunc(
		func(w http.ResponseWriter, _ *http.Request) { calls++; w.WriteHeader(http.StatusCreated) }))
	send := func(service, subject string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/transfers", strings.NewReader(`{}`))
		if service != "" {
			req = as(req, service, subject)
		}
		req.Header.Set("Idempotency-Key", "k")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	send("gateway", "alice")
	if rec := send("gateway", "alice"); calls != 1 || rec.Header().Get("Idempotent-Replayed") != "true" {
		t.Fatalf("the same principal's retry ran again: calls %d", calls)
	}
	send("gateway", "bob")
	send("transfer", "alice")
	if calls != 3 {
		t.Fatalf("calls = %d, want 3: another principal's key is another key", calls)
	}
	// No verified identity means a wiring mistake: refuse, never share a scope.
	if rec := send("", ""); rec.Code != http.StatusUnauthorized || calls != 3 {
		t.Fatalf("unverified caller = %d, calls %d", rec.Code, calls)
	}
}

func TestMiddlewareDoesNotStoreAServerFailure(t *testing.T) {
	var calls int
	handler := NewMiddleware(newFakeBackend(), nil).Handler(http.HandlerFunc(
		func(w http.ResponseWriter, _ *http.Request) {
			calls++
			if calls == 1 {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			w.WriteHeader(http.StatusCreated)
		}))
	for i, want := range []int{http.StatusInternalServerError, http.StatusCreated, http.StatusCreated} {
		req := as(httptest.NewRequest(http.MethodPost, "/transfers", strings.NewReader(`{}`)), "gateway", "alice")
		req.Header.Set("Idempotency-Key", "k")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("attempt %d = %d, want %d", i+1, rec.Code, want)
		}
	}
	if calls != 2 {
		t.Fatalf("calls = %d, want 2", calls)
	}
}

func TestMiddlewareReplaysAndRefuses(t *testing.T) {
	backend := newFakeBackend()
	mw := NewMiddleware(backend, nil)
	var calls int
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("X-Handler", "ran")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
	handler := mw.Handler(next)

	do := func(key, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/wallets/x/fund", strings.NewReader(body))
		req = as(req, "gateway", "test")
		req.Header.Set("Idempotency-Key", key)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	first := do("k1", `{"amount_minor":1000}`)
	if first.Code != http.StatusCreated || calls != 1 {
		t.Fatalf("first = %d, calls %d", first.Code, calls)
	}
	if first.Header().Get("Idempotent-Replayed") != "false" {
		t.Fatalf("first replay header = %q", first.Header().Get("Idempotent-Replayed"))
	}

	replay := do("k1", `{ "amount_minor": 1000 }`)
	if replay.Code != http.StatusCreated || replay.Body.String() != first.Body.String() {
		t.Fatalf("replay = %d %q", replay.Code, replay.Body.String())
	}
	if calls != 1 {
		t.Fatalf("replay executed the handler: calls %d", calls)
	}
	if replay.Header().Get("Idempotent-Replayed") != "true" {
		t.Fatalf("replay header = %q", replay.Header().Get("Idempotent-Replayed"))
	}

	conflict := do("k1", `{"amount_minor":2000}`)
	if conflict.Code != http.StatusUnprocessableEntity {
		t.Fatalf("reuse = %d, want 422", conflict.Code)
	}
	if calls != 1 {
		t.Fatalf("a reused key executed the handler")
	}

	missing := httptest.NewRequest(http.MethodPost, "/wallets/x/fund", strings.NewReader(`{}`))
	missing = as(missing, "gateway", "test")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, missing)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("missing key = %d, want 400", rec.Code)
	}
}

func TestMiddlewareRefusesWhileTheFirstIsRunning(t *testing.T) {
	backend := newFakeBackend()
	backend.records["gateway|test|POST /wallets/x/fund|k"] = Record{
		ID: "gateway|test|POST /wallets/x/fund|k", Fingerprint: Fingerprint("POST", "/wallets/x/fund", []byte(`{}`)),
		Status: "in_progress", ExpiresAt: time.Now().Add(time.Hour),
	}
	handler := NewMiddleware(backend, nil).Handler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Fatal("the handler ran for an in-progress key")
	}))

	req := httptest.NewRequest(http.MethodPost, "/wallets/x/fund", strings.NewReader(`{}`))
	req = as(req, "gateway", "test")
	req.Header.Set("Idempotency-Key", "k")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("in-progress = %d, want 409", rec.Code)
	}
}
