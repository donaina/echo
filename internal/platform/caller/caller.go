// Package caller is the service-to-service identity introduced in Stage 4.
// A service calling another signs a short-lived assertion naming itself, the
// user it acts for, and the scopes it holds. The callee verifies the
// signature against the caller's public key; the user id inside is data the
// wallet uses for its own authorisation, never an authority in itself.
package caller

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	apperr "github.com/donaina/echo/internal/platform/errors"
)

const (
	// Header carries the assertion: compact JSON, exactly as signed.
	Header = "X-Echo-Caller"
	// SignatureHeader carries the Ed25519 signature over that JSON.
	SignatureHeader = "X-Echo-Caller-Signature"
	// maxHeader bounds what a callee will read.
	maxHeader = 4 << 10
	// DefaultTTL is how long an assertion may be replayed. Short, because a
	// logout or revocation is enforced at the gateway, and this is the window
	// a callee can still act on a stale assertion.
	DefaultTTL = 30 * time.Second
)

// Identity is who is calling, and as whom.
type Identity struct {
	Service string   `json:"service"`
	Subject string   `json:"sub,omitempty"`
	Scopes  []string `json:"scope,omitempty"`
	Issued  int64    `json:"iat"`
	Expires int64    `json:"exp"`
}

// Has reports whether the caller holds scope.
func (i Identity) Has(scope string) bool {
	for _, s := range i.Scopes {
		if s == scope {
			return true
		}
	}
	return false
}

// Anonymous is the identity of a request that passed no assertion.
func (i Identity) Anonymous() bool { return i.Service == "" }

// Signer produces assertions for one service.
type Signer struct {
	service string
	key     ed25519.PrivateKey
	ttl     time.Duration
	now     func() time.Time
}

// NewSigner returns a Signer for service with key.
func NewSigner(service string, key ed25519.PrivateKey, ttl time.Duration) *Signer {
	if ttl <= 0 {
		ttl = DefaultTTL
	}
	return &Signer{service: service, key: key, ttl: ttl, now: time.Now}
}

// Assertion represents id as service, replacing the service and timestamps.
func (s *Signer) Assertion(id Identity) (value, signature string, err error) {
	now := s.now().UTC()
	id.Service = s.service
	id.Issued = now.Unix()
	id.Expires = now.Add(s.ttl).Unix()
	payload, err := json.Marshal(id)
	if err != nil {
		return "", "", err
	}
	sig := ed25519.Sign(s.key, payload)
	return string(payload), base64.RawURLEncoding.EncodeToString(sig), nil
}

// SetHeaders writes the assertion onto an outgoing request.
func (s *Signer) SetHeaders(r *http.Request, id Identity) error {
	value, sig, err := s.Assertion(id)
	if err != nil {
		return err
	}
	r.Header.Set(Header, value)
	r.Header.Set(SignatureHeader, sig)
	return nil
}

// Verifier checks assertions against a set of trusted service keys.
type Verifier struct {
	keys map[string]ed25519.PublicKey
	now  func() time.Time
	skew time.Duration
}

// NewVerifier returns a Verifier trusting keys, named by the service that
// owns each key.
func NewVerifier(keys map[string]ed25519.PublicKey) *Verifier {
	return &Verifier{keys: keys, now: time.Now, skew: 5 * time.Second}
}

// Middleware puts the verified Identity in the request context. A request
// without an assertion is refused: every service route in this platform is
// service-to-service.
func (v *Verifier) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, err := v.verify(r)
		if err != nil {
			apperr.Write(w, r, err)
			return
		}
		next.ServeHTTP(w, r.WithContext(WithIdentity(r.Context(), id)))
	})
}

func (v *Verifier) verify(r *http.Request) (Identity, error) {
	raw := r.Header.Get(Header)
	sigRaw := r.Header.Get(SignatureHeader)
	if raw == "" || sigRaw == "" {
		return Identity{}, apperr.New(apperr.Unauthenticated,
			"a signed caller identity is required")
	}
	if len(raw) > maxHeader {
		return Identity{}, apperr.New(apperr.Unauthenticated, "caller identity is too large")
	}

	var id Identity
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&id); err != nil {
		return Identity{}, apperr.New(apperr.Unauthenticated, "caller identity is malformed")
	}
	key, ok := v.keys[id.Service]
	if !ok {
		return Identity{}, apperr.New(apperr.Unauthenticated,
			"caller identity names a service we do not trust")
	}
	sig, err := base64.RawURLEncoding.DecodeString(sigRaw)
	if err != nil || len(sig) != ed25519.SignatureSize {
		return Identity{}, apperr.New(apperr.Unauthenticated, "caller signature is malformed")
	}
	if !ed25519.Verify(key, []byte(raw), sig) {
		return Identity{}, apperr.New(apperr.Unauthenticated, "caller signature does not verify")
	}

	now := v.now().UTC()
	if id.Expires == 0 || now.After(time.Unix(id.Expires, 0).Add(v.skew)) {
		return Identity{}, apperr.New(apperr.Unauthenticated, "caller identity has expired")
	}
	if id.Issued == 0 || time.Unix(id.Issued, 0).After(now.Add(v.skew)) {
		return Identity{}, apperr.New(apperr.Unauthenticated, "caller identity is not yet valid")
	}
	return id, nil
}

type ctxKey struct{}

// WithIdentity stores id in ctx.
func WithIdentity(ctx context.Context, id Identity) context.Context {
	return context.WithValue(ctx, ctxKey{}, id)
}

// From returns the verified identity carried by ctx.
func From(ctx context.Context) (Identity, bool) {
	id, ok := ctx.Value(ctxKey{}).(Identity)
	return id, ok
}

// Correlation is the request's correlation id: the gateway's header when it
// is present, the request id otherwise, and a stable placeholder for a call
// that did not pass through the transport.
func Correlation(r *http.Request) string {
	if c := r.Header.Get("X-Correlation-Id"); c != "" {
		return c
	}
	if id := r.Header.Get("X-Request-Id"); id != "" {
		return id
	}
	return "uncorrelated"
}
