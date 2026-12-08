package idempotency

import "testing"

// FuzzFingerprint asserts the two properties a caller relies on: the same
// bytes always produce the same fingerprint, and no input panics — arbitrary
// JSON is untrusted input on the money path.
func FuzzFingerprint(f *testing.F) {
	seeds := []string{
		`{"amount_minor":1000,"currency":"NGN"}`,
		`{ "amount_minor": 1000 , "currency": "NGN" }`,
		`{"amount":1e3}`,
		`[1,2,3]`,
		`"just a string"`,
		`{`,
		"",
	}
	for _, s := range seeds {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, body string) {
		a := Fingerprint("POST", "/wallets/x/fund", []byte(body))
		b := Fingerprint("POST", "/wallets/x/fund", []byte(body))
		if a != b {
			t.Fatalf("fingerprint is not deterministic for %q", body)
		}
		if len(a) != 64 {
			t.Fatalf("fingerprint %q is not a SHA-256 hex", a)
		}
	})
}
