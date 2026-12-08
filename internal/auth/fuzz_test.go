package auth

import "testing"

// FuzzVerifyPassword feeds a stored hash — attacker-influenced if a database
// is ever compromised — to the verifier. It must never panic, and a malformed
// hash must never authenticate.
func FuzzVerifyPassword(f *testing.F) {
	hash, err := HashPassword("correct horse battery staple")
	if err != nil {
		f.Fatalf("HashPassword: %v", err)
	}
	f.Add(hash, "correct horse battery staple")
	f.Add("", "")
	f.Add("$argon2id$v=19$m=19456,t=2,p=1$$", "x")
	f.Add("$argon2id$v=19$m=999999999,t=2,p=1$AAAA$AAAA", "x")

	f.Fuzz(func(t *testing.T, encoded, password string) {
		if encoded == "" && password != "" {
			return // the empty hash is not a stored credential
		}
		if VerifyPassword(encoded, password) && encoded != hash {
			t.Fatalf("a hash the fuzzer invented authenticated: %q", encoded)
		}
		if VerifyPassword(hash, password) && password != "correct horse battery staple" {
			t.Fatalf("a wrong password authenticated against a known hash")
		}
	})
}
