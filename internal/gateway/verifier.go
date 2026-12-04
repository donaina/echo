package gateway

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// Token is what a verified access token asserts.
type Token struct {
	Subject   string
	SessionID string
	Scopes    []string
	ExpiresAt time.Time
}

// Has reports whether the token carries scope.
func (t Token) Has(scope string) bool {
	for _, s := range t.Scopes {
		if s == scope {
			return true
		}
	}
	return false
}

// Verifier checks access tokens against the auth service's JWKS. It caches the
// key set, refetches when it expires, and refetches early when a token names a
// kid it has not seen — which is what makes key rotation work without a
// redeploy.
type Verifier struct {
	url    string
	client *http.Client
	ttl    time.Duration

	mu      sync.Mutex
	keys    map[string]ed25519.PublicKey
	fetched time.Time
}

// NewVerifier returns a Verifier that fetches jwksURL.
func NewVerifier(jwksURL string, client *http.Client) *Verifier {
	if client == nil {
		client = &http.Client{Timeout: 3 * time.Second}
	}
	return &Verifier{url: jwksURL, client: client, ttl: 5 * time.Minute}
}

// Verify parses and validates raw. The issuer and audience are checked; a
// token minted elsewhere is refused.
func (v *Verifier) Verify(raw string) (Token, error) {
	var out Token
	parsed, err := jwt.Parse(raw, func(t *jwt.Token) (any, error) {
		if t.Method.Alg() != jwt.SigningMethodEdDSA.Alg() {
			return nil, fmt.Errorf("gateway: unexpected algorithm %q", t.Method.Alg())
		}
		kid, _ := t.Header["kid"].(string)
		return v.key(kid)
	},
		jwt.WithIssuer("echo-auth"),
		jwt.WithAudience("echo-api"),
		jwt.WithExpirationRequired(),
		jwt.WithValidMethods([]string{jwt.SigningMethodEdDSA.Alg()}),
	)
	if err != nil {
		return out, fmt.Errorf("gateway: invalid token: %w", err)
	}
	claims, ok := parsed.Claims.(jwt.MapClaims)
	if !ok {
		return out, fmt.Errorf("gateway: invalid claims")
	}
	sub, _ := claims["sub"].(string)
	sid, _ := claims["sid"].(string)
	exp, _ := claims["exp"].(float64)
	if sub == "" || sid == "" {
		return out, fmt.Errorf("gateway: token has no subject or session")
	}
	out = Token{Subject: sub, SessionID: sid, ExpiresAt: time.Unix(int64(exp), 0)}
	if scopes, ok := claims["scope"].([]any); ok {
		for _, s := range scopes {
			if str, ok := s.(string); ok {
				out.Scopes = append(out.Scopes, str)
			}
		}
	}
	return out, nil
}

func (v *Verifier) key(kid string) (ed25519.PublicKey, error) {
	v.mu.Lock()
	defer v.mu.Unlock()

	stale := time.Since(v.fetched) > v.ttl
	if pub, ok := v.keys[kid]; ok && !stale {
		return pub, nil
	}
	if err := v.refreshLocked(); err != nil {
		// A key we already hold still verifies; an unknown one cannot.
		if pub, ok := v.keys[kid]; ok {
			return pub, nil
		}
		return nil, err
	}
	if pub, ok := v.keys[kid]; ok {
		return pub, nil
	}
	return nil, fmt.Errorf("gateway: unknown signing key %q", kid)
}

func (v *Verifier) refreshLocked() error {
	resp, err := v.client.Get(v.url)
	if err != nil {
		return fmt.Errorf("gateway: fetch jwks: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("gateway: fetch jwks: status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("gateway: read jwks: %w", err)
	}
	var set struct {
		Keys []struct {
			Kty string `json:"kty"`
			Crv string `json:"crv"`
			X   string `json:"x"`
			Kid string `json:"kid"`
		} `json:"keys"`
	}
	if err := json.Unmarshal(body, &set); err != nil {
		return fmt.Errorf("gateway: decode jwks: %w", err)
	}
	keys := make(map[string]ed25519.PublicKey, len(set.Keys))
	for _, k := range set.Keys {
		if k.Kty != "OKP" || k.Crv != "Ed25519" {
			continue
		}
		raw, err := base64.RawURLEncoding.DecodeString(k.X)
		if err != nil || len(raw) != ed25519.PublicKeySize {
			continue
		}
		keys[k.Kid] = ed25519.PublicKey(raw)
	}
	if len(keys) == 0 {
		return fmt.Errorf("gateway: jwks has no Ed25519 keys")
	}
	v.keys = keys
	v.fetched = time.Now()
	return nil
}
