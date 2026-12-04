package webhook

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Guard decides which destinations a webhook may reach. Loopback, link-local,
// RFC 1918 and the cloud metadata addresses are refused at subscription time
// and again at delivery time, because DNS can change between the two.
type Guard struct {
	allow map[string]bool // exact hosts permitted despite the rules (development)
}

// NewGuard returns a Guard. allowPrivate lists hosts that are allowed to be
// private, such as 127.0.0.1 for a local receiver; it is empty in production.
func NewGuard(allowPrivate []string) *Guard {
	allow := make(map[string]bool, len(allowPrivate))
	for _, h := range allowPrivate {
		if h = strings.TrimSpace(h); h != "" {
			allow[h] = true
		}
	}
	return &Guard{allow: allow}
}

// CheckURL refuses a URL that is not http(s) or resolves to a private address.
func (g *Guard) CheckURL(ctx context.Context, raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return fmt.Errorf("webhook: url is not valid")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("webhook: url must be http or https")
	}
	host := u.Hostname()
	if g.allow[host] {
		return nil
	}
	ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil || len(ips) == 0 {
		return fmt.Errorf("webhook: url host does not resolve")
	}
	for _, ip := range ips {
		if !public(ip.IP) {
			return fmt.Errorf("webhook: url resolves to a private address")
		}
	}
	return nil
}

// Client returns an HTTP client that resolves and pins the address it dials,
// follows no redirects, and refuses private destinations at connect time.
func (g *Guard) Client(timeout time.Duration) *http.Client {
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	transport := &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			if g.allow[host] {
				return dialer.DialContext(ctx, network, addr)
			}
			ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
			if err != nil || len(ips) == 0 {
				return nil, fmt.Errorf("webhook: host does not resolve")
			}
			for _, ip := range ips {
				if !public(ip.IP) {
					return nil, fmt.Errorf("webhook: refusing to connect to a private address")
				}
			}
			// Dial the address just checked, not the name: a second lookup
			// could answer differently (DNS rebinding).
			return dialer.DialContext(ctx, network, net.JoinHostPort(ips[0].IP.String(), port))
		},
		TLSHandshakeTimeout: 5 * time.Second,
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			// A redirect is how an allowlisted host becomes an internal one.
			return http.ErrUseLastResponse
		},
	}
}

func public(ip net.IP) bool {
	if ip == nil {
		return false
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsUnspecified() ||
		ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsMulticast() || ip.IsInterfaceLocalMulticast() {
		return false
	}
	// IPv4-mapped forms of the above.
	if v4 := ip.To4(); v4 != nil {
		if v4[0] == 0 || v4[0] == 127 || v4[0] == 10 {
			return false
		}
		if v4[0] == 169 && v4[1] == 254 { // link-local, including 169.254.169.254
			return false
		}
		if v4[0] == 192 && v4[1] == 168 {
			return false
		}
		if v4[0] == 172 && v4[1] >= 16 && v4[1] <= 31 {
			return false
		}
	}
	return true
}
