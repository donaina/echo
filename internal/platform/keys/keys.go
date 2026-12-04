// Package keys loads and generates the Ed25519 key pairs the platform signs
// with: access tokens, and the caller identity a service presents to another.
// Private keys never leave the process that owns them; public keys are the
// only thing shared.
package keys

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Pair is a private key and the public half derived from it.
type Pair struct {
	Private ed25519.PrivateKey
	Public  ed25519.PublicKey
}

// KID is the key id: a hash of the public key, so two verifiers can name the
// same key without a registry.
func (p Pair) KID() string { return KeyID(p.Public) }

// KeyID names a public key.
func KeyID(pub ed25519.PublicKey) string {
	sum := sha256.Sum256(pub)
	return base64.RawURLEncoding.EncodeToString(sum[:8])
}

// Generate writes a new private key to path (0600) and its public half to
// path with ".pub.pem". It refuses to overwrite an existing private key.
func Generate(path string) (Pair, error) {
	if _, err := os.Stat(path); err == nil {
		return Pair{}, fmt.Errorf("keys: %s already exists", path)
	}
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return Pair{}, fmt.Errorf("keys: generate: %w", err)
	}
	privDER, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		return Pair{}, fmt.Errorf("keys: marshal private: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return Pair{}, fmt.Errorf("keys: create directory: %w", err)
	}
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{
		Type: "PRIVATE KEY", Bytes: privDER,
	}), 0o600); err != nil {
		return Pair{}, fmt.Errorf("keys: write private: %w", err)
	}
	if err := WritePublic(path+".pub.pem", pub); err != nil {
		return Pair{}, err
	}
	return Pair{Private: priv, Public: pub}, nil
}

// WritePublic writes a public key in PEM form.
func WritePublic(path string, pub ed25519.PublicKey) error {
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		return fmt.Errorf("keys: marshal public: %w", err)
	}
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{
		Type: "PUBLIC KEY", Bytes: der,
	}), 0o644); err != nil {
		return fmt.Errorf("keys: write public: %w", err)
	}
	return nil
}

// LoadPrivate reads a PKCS#8 Ed25519 private key and derives its public half.
func LoadPrivate(path string) (Pair, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return Pair{}, fmt.Errorf("keys: read %s: %w", path, err)
	}
	block, _ := pem.Decode(raw)
	if block == nil {
		return Pair{}, fmt.Errorf("keys: %s is not PEM", path)
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return Pair{}, fmt.Errorf("keys: parse %s: %w", path, err)
	}
	priv, ok := parsed.(ed25519.PrivateKey)
	if !ok {
		return Pair{}, fmt.Errorf("keys: %s is not an Ed25519 key", path)
	}
	return Pair{Private: priv, Public: priv.Public().(ed25519.PublicKey)}, nil
}

// LoadPublic reads a PKIX Ed25519 public key.
func LoadPublic(path string) (ed25519.PublicKey, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("keys: read %s: %w", path, err)
	}
	block, _ := pem.Decode(raw)
	if block == nil {
		return nil, fmt.Errorf("keys: %s is not PEM", path)
	}
	parsed, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("keys: parse %s: %w", path, err)
	}
	pub, ok := parsed.(ed25519.PublicKey)
	if !ok {
		return nil, fmt.Errorf("keys: %s is not an Ed25519 key", path)
	}
	return pub, nil
}

// LoadPublicDir reads every *.pub.pem in dir, returning them keyed by the
// name before the first dot: gateway.pub.pem is the key named "gateway".
func LoadPublicDir(dir string) (map[string]ed25519.PublicKey, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("keys: read %s: %w", dir, err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".pub.pem") {
			names = append(names, e.Name())
		}
	}
	if len(names) == 0 {
		return nil, fmt.Errorf("keys: no *.pub.pem in %s", dir)
	}
	sort.Strings(names)
	out := make(map[string]ed25519.PublicKey, len(names))
	for _, name := range names {
		pub, err := LoadPublic(filepath.Join(dir, name))
		if err != nil {
			return nil, err
		}
		// gateway.pem.pub.pem is the key named "gateway": the first segment
		// before a dot is the service, whatever the file's other suffixes.
		service, _, _ := strings.Cut(name, ".")
		out[service] = pub
	}
	return out, nil
}
