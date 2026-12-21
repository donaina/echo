package gateway

import (
	"net/http"
	"net/netip"
	"testing"
)

func TestClientIPBelievesHeadersOnlyFromATrustedProxy(t *testing.T) {
	trusted, err := ParseTrustedProxies("172.16.0.0/12, 127.0.0.1")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}

	cases := []struct {
		name      string
		remote    string
		cf        string
		forwarded string
		want      string
	}{
		{
			name:   "a stranger's forward headers are a claim",
			remote: "203.0.113.7:51000",
			cf:     "198.51.100.9",
			want:   "203.0.113.7",
		},
		{
			name:      "a stranger's x-forwarded-for is a claim",
			remote:    "203.0.113.7:51000",
			forwarded: "198.51.100.9",
			want:      "203.0.113.7",
		},
		{
			name:      "cloudflare's header wins from a trusted peer",
			remote:    "172.31.0.1:40000",
			cf:        "198.51.100.9",
			forwarded: "192.0.2.1",
			want:      "198.51.100.9",
		},
		{
			name:      "x-forwarded-for is read from the right, skipping trusted hops",
			remote:    "172.31.0.1:40000",
			forwarded: "9.9.9.9, 198.51.100.9, 172.31.0.9",
			want:      "198.51.100.9",
		},
		{
			name:      "a trusted chain with no client address falls back to the peer",
			remote:    "172.31.0.1:40000",
			forwarded: "172.31.0.9, 127.0.0.1",
			want:      "172.31.0.1",
		},
		{
			name:      "malformed headers fall back to the peer",
			remote:    "172.31.0.1:40000",
			cf:        "not-an-address",
			forwarded: "also, not, addresses",
			want:      "172.31.0.1",
		},
		{
			name:   "an empty trusted list believes nothing",
			remote: "127.0.0.1:40000",
			cf:     "198.51.100.9",
			want:   "127.0.0.1",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var proxies []netip.Prefix
			if tc.name != "an empty trusted list believes nothing" {
				proxies = trusted
			}
			g := &Gateway{cfg: Config{TrustedProxies: proxies, ClientIPHeader: "CF-Connecting-IP"}}
			r, err := http.NewRequest(http.MethodGet, "http://gateway.test/healthz", nil)
			if err != nil {
				t.Fatalf("request: %v", err)
			}
			r.RemoteAddr = tc.remote
			if tc.cf != "" {
				r.Header.Set("CF-Connecting-IP", tc.cf)
			}
			if tc.forwarded != "" {
				r.Header.Set("X-Forwarded-For", tc.forwarded)
			}
			if got := g.clientIP(r); got != tc.want {
				t.Fatalf("clientIP = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestClientIPBelievesAnEdgeHeaderOnlyWhenConfigured: a proxy that is not
// Cloudflare passes a client's CF-Connecting-IP through untouched, so
// believing it unasked lets a client pick a fresh rate-limit bucket at will.
func TestClientIPBelievesAnEdgeHeaderOnlyWhenConfigured(t *testing.T) {
	trusted, err := ParseTrustedProxies("172.16.0.0/12")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, header, cf, want string
		forwarded              []string
	}{
		{"unconfigured, the header is a claim", "", "192.0.2.66", "198.51.100.9", []string{"198.51.100.9"}},
		{"configured, the edge's header wins", "CF-Connecting-IP", "192.0.2.66", "192.0.2.66", []string{"198.51.100.9"}},
		{"configured but absent, x-forwarded-for decides", "CF-Connecting-IP", "", "198.51.100.9", []string{"198.51.100.9"}},
		{"a proxy that adds its own line is still read last", "", "", "198.51.100.9", []string{"192.0.2.66", "198.51.100.9"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := &Gateway{cfg: Config{TrustedProxies: trusted, ClientIPHeader: tc.header}}
			r, err := http.NewRequest(http.MethodGet, "http://gateway.test/healthz", nil)
			if err != nil {
				t.Fatal(err)
			}
			r.RemoteAddr = "172.31.0.1:40000"
			if tc.cf != "" {
				r.Header.Set("CF-Connecting-IP", tc.cf)
			}
			for _, line := range tc.forwarded {
				r.Header.Add("X-Forwarded-For", line)
			}
			if got := g.clientIP(r); got != tc.want {
				t.Fatalf("clientIP = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestClientIPTreatsAMalformedPeerAsItself(t *testing.T) {
	g := &Gateway{}
	r, err := http.NewRequest(http.MethodGet, "http://gateway.test/healthz", nil)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	r.RemoteAddr = "not a socket"
	if got := g.clientIP(r); got != "not a socket" {
		t.Fatalf("clientIP = %q, want the raw peer", got)
	}
}

func TestParseTrustedProxies(t *testing.T) {
	got, err := ParseTrustedProxies(" 10.0.0.0/8, 172.16.0.0/12 ,127.0.0.1, ::1 ")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	want := []netip.Prefix{
		netip.MustParsePrefix("10.0.0.0/8"),
		netip.MustParsePrefix("172.16.0.0/12"),
		netip.MustParsePrefix("127.0.0.1/32"),
		netip.MustParsePrefix("::1/128"),
	}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("prefix %d = %v, want %v", i, got[i], want[i])
		}
	}

	if got, err := ParseTrustedProxies(""); err != nil || got != nil {
		t.Fatalf("empty: got %v, %v; want no prefixes and no error", got, err)
	}
	if _, err := ParseTrustedProxies("10.0.0.0/33"); err == nil {
		t.Fatal("a bad prefix was accepted")
	}
	if _, err := ParseTrustedProxies(" , "); err == nil {
		t.Fatal("an empty list was accepted")
	}
}
