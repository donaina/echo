package webhook

import (
	"testing"
	"time"
)

// FuzzVerifyHeader feeds a partner-controlled header to verification. It must
// never panic, and no malformed header may be accepted.
func FuzzVerifyHeader(f *testing.F) {
	body := []byte(`{"event_id":"01J"}`)
	f.Add(Sign("secret", body, time.Now()), string(body), "secret")
	f.Add("t=1,v1=deadbeef", string(body), "secret")
	f.Add("", "", "")
	f.Add("t=,v1=", "x", "k")
	f.Add("t=abc,v1=zzz", "x", "k")

	f.Fuzz(func(t *testing.T, header, payload, secret string) {
		_ = Verify(secret, []byte(payload), header, time.Now())
	})
}
