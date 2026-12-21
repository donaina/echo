package auth_test

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/donaina/echo/internal/auth"
	"github.com/donaina/echo/internal/platform/keys"
)

// published returns the public keys the JWKS document advertises.
func published(t *testing.T, k *auth.Keyset) map[string]bool {
	t.Helper()
	raw, err := k.JWKS()
	if err != nil {
		t.Fatal(err)
	}
	var set struct {
		Keys []struct {
			X string `json:"x"`
		} `json:"keys"`
	}
	if err := json.Unmarshal(raw, &set); err != nil {
		t.Fatal(err)
	}
	out := map[string]bool{}
	for _, key := range set.Keys {
		out[key.X] = true
	}
	return out
}

func encoded(pub ed25519.PublicKey) string { return base64.RawURLEncoding.EncodeToString(pub) }

func generate(t *testing.T, path string) keys.Pair {
	t.Helper()
	pair, err := keys.Generate(path)
	if err != nil {
		t.Fatal(err)
	}
	return pair
}

// TestJWKSAlwaysPublishesTheActiveKey: a published directory adds retired
// keys. It never replaces the key that signs, or no token would verify.
func TestJWKSAlwaysPublishesTheActiveKey(t *testing.T) {
	signing, retired := t.TempDir(), t.TempDir()
	active := generate(t, filepath.Join(signing, "auth.pem"))
	old := generate(t, filepath.Join(retired, "auth-old.pem"))

	keyset, err := auth.LoadKeyset(filepath.Join(signing, "auth.pem"), retired)
	if err != nil {
		t.Fatal(err)
	}
	got := published(t, keyset)
	if !got[encoded(active.Public)] || !got[encoded(old.Public)] || len(got) != 2 {
		t.Fatalf("published %d keys (active %v, retired %v), want exactly both",
			len(got), got[encoded(active.Public)], got[encoded(old.Public)])
	}
}

// TestCallerKeyIsNeverATokenKey: a caller key in the JWKS lets the service
// that holds it mint a token for any user.
func TestCallerKeyIsNeverATokenKey(t *testing.T) {
	jwt, callers := t.TempDir(), t.TempDir()
	generate(t, filepath.Join(jwt, "auth.pem"))
	transfer := generate(t, filepath.Join(callers, "transfer.pem"))
	trusted := map[string]ed25519.PublicKey{"transfer": transfer.Public}

	clean, err := auth.LoadKeyset(filepath.Join(jwt, "auth.pem"), jwt)
	if err != nil {
		t.Fatal(err)
	}
	if err := clean.RejectCallerKeys(trusted); err != nil {
		t.Fatalf("separate keys were refused: %v", err)
	}
	mixed, err := auth.LoadKeyset(filepath.Join(jwt, "auth.pem"), callers)
	if err != nil {
		t.Fatal(err)
	}
	if err := mixed.RejectCallerKeys(trusted); err == nil {
		t.Fatal("a caller key was accepted as a token key")
	}
}
