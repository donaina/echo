package webhook

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// SignatureHeader is the header a partner verifies.
const SignatureHeader = "Webhook-Signature"

// Tolerance is how old a signature may be. A captured delivery replayed after
// this window fails verification.
const Tolerance = 5 * time.Minute

// Sign renders `t=<unix>,v1=<hex HMAC-SHA256(secret, t + "." + body)>`.
func Sign(secret string, body []byte, at time.Time) string {
	t := strconv.FormatInt(at.Unix(), 10)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(t))
	mac.Write([]byte("."))
	mac.Write(body)
	return fmt.Sprintf("t=%s,v1=%s", t, hex.EncodeToString(mac.Sum(nil)))
}

// Verify checks a signature the way a partner should: constant-time HMAC
// comparison, and a timestamp inside the tolerance.
func Verify(secret string, body []byte, header string, now time.Time) error {
	var t string
	var v1 string
	for _, part := range strings.Split(header, ",") {
		switch {
		case len(part) > 2 && part[:2] == "t=":
			t = part[2:]
		case len(part) > 3 && part[:3] == "v1=":
			v1 = part[3:]
		}
	}
	if t == "" || v1 == "" {
		return fmt.Errorf("webhook: signature header is malformed")
	}
	seconds, err := strconv.ParseInt(t, 10, 64)
	if err != nil {
		return fmt.Errorf("webhook: signature timestamp is not a number")
	}
	at := time.Unix(seconds, 0)
	if now.Sub(at) > Tolerance || at.Sub(now) > Tolerance {
		return fmt.Errorf("webhook: signature timestamp is outside the tolerance")
	}
	want := Sign(secret, body, at)
	var expected string
	for _, part := range strings.Split(want, ",") {
		if len(part) > 3 && part[:3] == "v1=" {
			expected = part[3:]
		}
	}
	if !hmac.Equal([]byte(expected), []byte(v1)) {
		return fmt.Errorf("webhook: signature does not match")
	}
	return nil
}
