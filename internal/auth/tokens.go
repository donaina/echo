package auth

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/donaina/echo/internal/platform/keys"
)

// Issuer and audience are fixed: a token minted anywhere else is refused.
const (
	Issuer   = "echo-auth"
	Audience = "echo-api"
)

// Claims are the access token's payload: who, which session, and what they
// may do. No email, no role soup — the wallet resolves what it needs.
type Claims struct {
	SessionID string   `json:"sid"`
	Scope     []string `json:"scope"`
	jwt.RegisteredClaims
}

// Keyset holds the key that signs and every public key that verifies.
type Keyset struct {
	active    keys.Pair
	published []ed25519.PublicKey
	now       func() time.Time
}

// LoadKeyset reads the active signing key and publishes it, plus every public
// key in publishedDir when one is given. A rotated-out key stays published
// until the longest token it signed has expired.
func LoadKeyset(activePath, publishedDir string) (*Keyset, error) {
	pair, err := keys.LoadPrivate(activePath)
	if err != nil {
		return nil, err
	}
	published := []ed25519.PublicKey{pair.Public}
	if publishedDir != "" {
		all, err := keys.LoadPublicDir(publishedDir)
		if err != nil {
			return nil, err
		}
		// The active key stays first: a directory without it would publish a
		// set that verifies none of the tokens this service signs.
		seen := map[string]bool{pair.KID(): true}
		for _, pub := range all {
			id := keys.KeyID(pub)
			if !seen[id] {
				seen[id] = true
				published = append(published, pub)
			}
		}
	}
	return &Keyset{active: pair, published: published, now: time.Now}, nil
}

// KID is the active signing key's id.
func (k *Keyset) KID() string { return k.active.KID() }

// Issue signs an access token for a session.
func (k *Keyset) Issue(userID, sessionID string, scopes []string, ttl time.Duration) (string, error) {
	now := k.now().UTC()
	claims := Claims{
		SessionID: sessionID,
		Scope:     scopes,
		RegisteredClaims: jwt.RegisteredClaims{
			Subject:   userID,
			Issuer:    Issuer,
			Audience:  jwt.ClaimStrings{Audience},
			IssuedAt:  jwt.NewNumericDate(now),
			NotBefore: jwt.NewNumericDate(now.Add(-5 * time.Second)),
			ExpiresAt: jwt.NewNumericDate(now.Add(ttl)),
			ID:        sessionID,
		},
	}
	token := jwt.NewWithClaims(jwt.SigningMethodEdDSA, claims)
	token.Header["kid"] = k.KID()
	signed, err := token.SignedString(k.active.Private)
	if err != nil {
		return "", fmt.Errorf("auth: sign token: %w", err)
	}
	return signed, nil
}

// Verify checks a token this service issued. The gateway verifies against
// JWKS instead; this is for introspection and logout.
func (k *Keyset) Verify(raw string) (Claims, error) {
	var claims Claims
	_, err := jwt.ParseWithClaims(raw, &claims, func(t *jwt.Token) (any, error) {
		if t.Method.Alg() != jwt.SigningMethodEdDSA.Alg() {
			return nil, fmt.Errorf("unexpected algorithm %q", t.Method.Alg())
		}
		return k.active.Public, nil
	},
		jwt.WithIssuer(Issuer),
		jwt.WithAudience(Audience),
		jwt.WithExpirationRequired(),
		jwt.WithTimeFunc(k.now),
	)
	if err != nil {
		return Claims{}, fmt.Errorf("auth: invalid token: %w", err)
	}
	return claims, nil
}

// RejectCallerKeys refuses a keyset that publishes a service's caller key.
// The gateway accepts a token signed by any published key, so the service
// holding that one could mint a token for any user.
func (k *Keyset) RejectCallerKeys(trusted map[string]ed25519.PublicKey) error {
	for service, pub := range trusted {
		for _, token := range k.published {
			if pub.Equal(token) {
				return fmt.Errorf("auth: %s's caller key is published as a token key", service)
			}
		}
	}
	return nil
}

// PublicKeys is every key the JWKS advertises.
func (k *Keyset) PublicKeys() []ed25519.PublicKey { return k.published }

// JWKS renders the public keys as a JWK Set.
func (k *Keyset) JWKS() ([]byte, error) {
	type jwk struct {
		Kty string `json:"kty"`
		Crv string `json:"crv"`
		X   string `json:"x"`
		Kid string `json:"kid"`
		Alg string `json:"alg"`
		Use string `json:"use"`
	}
	set := struct {
		Keys []jwk `json:"keys"`
	}{}
	for _, pub := range k.published {
		set.Keys = append(set.Keys, jwk{
			Kty: "OKP",
			Crv: "Ed25519",
			X:   base64.RawURLEncoding.EncodeToString(pub),
			Kid: keys.KeyID(pub),
			Alg: "EdDSA",
			Use: "sig",
		})
	}
	return json.Marshal(set)
}
