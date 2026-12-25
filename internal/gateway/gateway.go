// Package gateway is the only public surface. It verifies tokens, applies
// rate limits, signs a caller identity for the service behind it, and proxies.
// It makes no authorisation decision about money: the wallet does that,
// against the account row it is about to debit.
package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/donaina/echo/internal/platform/caller"
	apperr "github.com/donaina/echo/internal/platform/errors"
)

// SessionDenylist is the revocation list. The gateway reads it; the auth
// service writes it.
type SessionDenylist interface {
	Denied(ctx context.Context, sessionID string) (bool, error)
}

// Config wires the gateway.
type Config struct {
	Auth         *url.URL
	Wallet       *url.URL
	Transfer     *url.URL
	Notification *url.URL
	Webhook      *url.URL
	Recon        *url.URL
	Feed         *url.URL

	Verifier *Verifier
	Limiter  *Limiter
	Denylist SessionDenylist
	Signer   *caller.Signer
	Logger   *slog.Logger
	Client   *http.Client

	// UpstreamTimeout is shorter than any downstream service's read timeout,
	// so the gateway is never the last one waiting.
	UpstreamTimeout time.Duration
	MaxBodyBytes    int64

	// TrustedProxies are the networks whose forwarded address headers are
	// believed. Empty means the direct peer is the client: a header from an
	// arbitrary hop is a claim, and a rate limit keyed on a claim is no limit.
	TrustedProxies []netip.Prefix

	// ClientIPHeader names the one header the edge overwrites with the
	// client's address, such as CF-Connecting-IP behind Cloudflare. Empty
	// means none: any other proxy passes a client's copy through untouched.
	ClientIPHeader string
}

// Gateway routes public requests to the services behind them.
type Gateway struct {
	cfg Config
	mux *http.ServeMux
}

// New builds the gateway's handler.
func New(cfg Config) *Gateway {
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.Client == nil {
		t := cfg.UpstreamTimeout
		if t <= 0 {
			t = 3 * time.Second
		}
		cfg.Client = &http.Client{Timeout: t}
	}
	if cfg.MaxBodyBytes <= 0 {
		cfg.MaxBodyBytes = 1 << 20
	}
	g := &Gateway{cfg: cfg, mux: http.NewServeMux()}

	// Public identity routes. They carry no caller assertion: there is no
	// authenticated caller yet.
	g.public("POST /v1/auth/register", cfg.Auth, "/auth/register", "auth:register", true)
	g.public("POST /v1/auth/login", cfg.Auth, "/auth/login", "auth:login", true)
	g.public("POST /v1/auth/refresh", cfg.Auth, "/auth/refresh", "auth:login", false)
	g.public("POST /v1/auth/logout", cfg.Auth, "/auth/logout", "default", false)
	g.public("POST /v1/auth/introspect", cfg.Auth, "/auth/introspect", "default", false)
	g.public("GET /v1/auth/.well-known/jwks.json", cfg.Auth, "/auth/.well-known/jwks.json", "default", false)

	// Money routes. The gateway establishes identity and scope; ownership is
	// the wallet's decision.
	g.authed("POST /v1/wallets", cfg.Wallet, "/wallets", "wallet:write", nil)
	g.authed("GET /v1/wallets/{id}", cfg.Wallet, "/wallets/{id}", "wallet:read", nil)
	g.authed("GET /v1/wallets/{id}/entries", cfg.Wallet, "/wallets/{id}/entries", "wallet:read", nil)
	g.authed("POST /v1/wallets/{id}/fund", cfg.Wallet, "/wallets/{id}/fund", "wallet:write", []string{"wallet:write"})
	g.authed("POST /v1/accounts/{id}/mapping", cfg.Wallet, "/accounts/{id}/mapping", "wallet:write", []string{"wallet:write"})
	g.authed("POST /v1/wallets/{id}/withdraw", cfg.Wallet, "/wallets/{id}/withdraw", "wallet:write", nil)
	g.authed("POST /v1/transfers/internal", cfg.Wallet, "/transfers/internal", "transfer:create", []string{"transfer:create"})
	g.authed("POST /v1/transfers", cfg.Transfer, "/transfers", "transfer:create", []string{"transfer:create"})
	g.authed("GET /v1/transfers/{id}", cfg.Transfer, "/transfers/{id}", "transfer:read", nil)
	g.authed("GET /v1/notifications", cfg.Notification, "/notifications", "wallet:read", nil)
	g.authed("POST /v1/webhooks/subscriptions", cfg.Webhook, "/webhooks/subscriptions", "default", []string{"command:execute"})
	g.authed("GET /v1/webhooks/subscriptions", cfg.Webhook, "/webhooks/subscriptions", "default", nil)
	g.authed("POST /v1/webhooks/subscriptions/{id}/replay", cfg.Webhook, "/webhooks/subscriptions/{id}/replay", "default", []string{"command:execute"})
	g.authed("POST /v1/webhooks/subscriptions/{id}/disable", cfg.Webhook, "/webhooks/subscriptions/{id}/disable", "default", []string{"command:execute"})

	// The back-office feed (seam C, outbound): a projection, allowed to lag,
	// read with the operator/partner read scope.
	// The back office's commands (seam C, inbound). Six commands, every one
	// attributed and idempotent by its command id. Settling an unknown transfer
	// (ADR 0012) or a refused posting (ADR 0013) has its own scope.
	g.authed("POST /v1/commands/transfer/place-hold-for-review", cfg.Wallet, "/commands/transfer/place-hold-for-review", "default", []string{"command:execute"})
	g.authed("POST /v1/commands/transfer/release-review-hold", cfg.Wallet, "/commands/transfer/release-review-hold", "default", []string{"command:execute"})
	g.authed("POST /v1/commands/statement/request", cfg.Wallet, "/commands/statement/request", "default", []string{"command:execute"})
	g.authed("GET /v1/statements/{id}", cfg.Wallet, "/statements/{id}", "default", []string{"command:execute"})
	g.authed("POST /v1/commands/posting/settle-refused", cfg.Wallet, "/commands/posting/settle-refused", "default", []string{"posting:settle"})
	g.authed("GET /v1/commands/posting/settle-refused/{id}", cfg.Wallet, "/commands/posting/settle-refused/{id}", "default", []string{"posting:settle"})
	g.authed("POST /v1/commands/posting/settle-refused/{id}/approve", cfg.Wallet, "/commands/posting/settle-refused/{id}/approve", "default", []string{"posting:settle"})
	g.authed("POST /v1/commands/transfer/settle-unknown", cfg.Transfer, "/commands/transfer/settle-unknown", "default", []string{"transfer:settle"})
	g.authed("GET /v1/commands/transfer/settle-unknown/{id}", cfg.Transfer, "/commands/transfer/settle-unknown/{id}", "default", []string{"transfer:settle"})
	g.authed("POST /v1/commands/transfer/settle-unknown/{id}/approve", cfg.Transfer, "/commands/transfer/settle-unknown/{id}/approve", "default", []string{"transfer:settle"})
	g.authed("POST /v1/commands/dispute/register", cfg.Transfer, "/commands/dispute/register", "default", []string{"command:execute"})

	g.authed("GET /v1/feed/events", cfg.Feed, "/feed/events", "feed:read", []string{"feed:read"})
	g.authed("GET /v1/feed/wallets/{id}", cfg.Feed, "/feed/wallets/{id}", "feed:read", []string{"feed:read"})

	g.authed("GET /v1/settlement/cycles", cfg.Transfer, "/settlement/cycles", "default", []string{"transfer:read"})
	g.authed("POST /v1/settlement/cycles", cfg.Transfer, "/settlement/cycles", "default", []string{"command:execute"})

	// Reconciliation is an operator surface: reading it needs recon:read,
	// changing a break needs recon:resolve.
	g.authed("GET /v1/recon/runs", cfg.Recon, "/recon/runs", "default", []string{"recon:read"})
	g.authed("GET /v1/recon/runs/{id}", cfg.Recon, "/recon/runs/{id}", "default", []string{"recon:read"})
	g.authed("POST /v1/recon/runs", cfg.Recon, "/recon/runs", "default", []string{"recon:resolve"})
	g.authed("GET /v1/recon/breaks", cfg.Recon, "/recon/breaks", "default", []string{"recon:read"})
	g.authed("GET /v1/recon/breaks/{id}", cfg.Recon, "/recon/breaks/{id}", "default", []string{"recon:read"})
	g.authed("POST /v1/recon/breaks/{id}/assign", cfg.Recon, "/recon/breaks/{id}/assign", "default", []string{"recon:resolve"})
	g.authed("POST /v1/recon/breaks/{id}/resolve", cfg.Recon, "/recon/breaks/{id}/resolve", "default", []string{"recon:resolve"})
	g.authed("POST /v1/recon/breaks/{id}/note", cfg.Recon, "/recon/breaks/{id}/note", "default", []string{"recon:resolve"})

	// Everything else is not part of the API.
	g.mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		apperr.Write(w, r, apperr.New(apperr.NotFound, "no such route"))
	})
	return g
}

func (g *Gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) { g.mux.ServeHTTP(w, r) }

// public registers a route that needs no access token.
func (g *Gateway) public(pattern string, upstream *url.URL, path, class string, limitByEmail bool) {
	g.mux.Handle(pattern, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := g.bufferBody(w, r)
		if err != nil {
			apperr.Write(w, r, err)
			return
		}
		allowed, retry, err := g.limit(r.Context(), class, g.clientIP(r))
		if err != nil {
			apperr.Write(w, r, err)
			return
		}
		if limitByEmail {
			if email := emailFrom(body); email != "" {
				okEmail, retryEmail, err := g.limit(r.Context(), class, "email:"+strings.ToLower(email))
				if err != nil {
					apperr.Write(w, r, err)
					return
				}
				if !okEmail {
					allowed, retry = false, retryEmail
				}
			}
		}
		if !allowed {
			tooMany(w, r, retry)
			return
		}
		g.forward(w, r, upstream, path, caller.Identity{}, body, true)
	}))
}

// authed registers a route that requires a valid access token.
func (g *Gateway) authed(pattern string, upstream *url.URL, path, class string, required []string) {
	g.mux.Handle(pattern, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := g.bufferBody(w, r)
		if err != nil {
			apperr.Write(w, r, err)
			return
		}
		token, err := g.verifyBearer(r)
		if err != nil {
			apperr.Write(w, r, err)
			return
		}
		for _, scope := range required {
			if !token.Has(scope) {
				apperr.Write(w, r, apperr.New(apperr.Forbidden,
					"the token does not carry "+scope))
				return
			}
		}
		allowed, retry, err := g.limit(r.Context(), class, token.Subject)
		if err != nil {
			apperr.Write(w, r, err)
			return
		}
		if !allowed {
			tooMany(w, r, retry)
			return
		}
		// The user id travels as data; the authority to make the call is the
		// signature. The wallet decides whether this subject owns the account.
		g.forward(w, r, upstream, path, caller.Identity{
			Subject: token.Subject,
			Scopes:  token.Scopes,
		}, body, false)
	}))
}

func (g *Gateway) verifyBearer(r *http.Request) (Token, error) {
	raw := bearerToken(r)
	if raw == "" {
		return Token{}, apperr.New(apperr.Unauthenticated, "an access token is required")
	}
	token, err := g.cfg.Verifier.Verify(raw)
	if err != nil {
		return Token{}, apperr.New(apperr.TokenExpired, "the access token is not valid")
	}
	if g.cfg.Denylist != nil {
		denied, err := g.cfg.Denylist.Denied(r.Context(), token.SessionID)
		if err != nil {
			// Redis is down. Access tokens live fifteen minutes; failing every
			// request closed would be a larger outage than the revocation lag.
			g.cfg.Logger.WarnContext(r.Context(), "denylist unavailable, allowing request", "err", err)
		} else if denied {
			return Token{}, apperr.New(apperr.Unauthenticated, "the session has been revoked")
		}
	}
	return token, nil
}

func (g *Gateway) limit(ctx context.Context, class, principal string) (bool, time.Duration, error) {
	if g.cfg.Limiter == nil {
		return true, 0, nil
	}
	return g.cfg.Limiter.Allow(ctx, class, principal)
}

func (g *Gateway) bufferBody(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	if r.Body == nil {
		return nil, nil
	}
	limited := http.MaxBytesReader(w, r.Body, g.cfg.MaxBodyBytes)
	body, err := io.ReadAll(limited)
	if err != nil {
		return nil, apperr.New(apperr.ValidationFailed, "the request body is too large")
	}
	return body, nil
}

// forward sends the request upstream with a freshly built header set: nothing
// the client sent that could look like an internal identity survives.
func (g *Gateway) forward(w http.ResponseWriter, r *http.Request, upstream *url.URL, path string, id caller.Identity, body []byte, passAuth bool) {
	target := *upstream
	target.Path = strings.ReplaceAll(path, "{id}", r.PathValue("id"))
	target.RawQuery = r.URL.RawQuery

	req, err := http.NewRequestWithContext(r.Context(), r.Method, target.String(), bytes.NewReader(body))
	if err != nil {
		apperr.Write(w, r, apperr.New(apperr.InternalError, "internal error"))
		return
	}
	if ct := r.Header.Get("Content-Type"); ct != "" {
		req.Header.Set("Content-Type", ct)
	}
	if accept := r.Header.Get("Accept"); accept != "" {
		req.Header.Set("Accept", accept)
	}
	if passAuth {
		if auth := r.Header.Get("Authorization"); auth != "" {
			req.Header.Set("Authorization", auth)
		}
		if cookie := r.Header.Get("Cookie"); cookie != "" {
			req.Header.Set("Cookie", cookie)
		}
	}
	if key := r.Header.Get("Idempotency-Key"); key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	if rid := r.Header.Get("X-Request-Id"); rid != "" {
		req.Header.Set("X-Request-Id", rid)
	}
	if corr := r.Header.Get("X-Correlation-Id"); corr != "" {
		req.Header.Set("X-Correlation-Id", corr)
	}
	// A public route has no authenticated caller, and the service behind it
	// needs no assertion: only a request that carries a subject is signed.
	if g.cfg.Signer != nil && id.Subject != "" {
		if err := g.cfg.Signer.SetHeaders(req, id); err != nil {
			apperr.Write(w, r, apperr.New(apperr.InternalError, "internal error"))
			return
		}
	}

	resp, err := g.cfg.Client.Do(req)
	if err != nil {
		g.cfg.Logger.WarnContext(r.Context(), "upstream failed", "path", target.Path, "err", err)
		apperr.Write(w, r, apperr.New(apperr.DependencyUnavailable,
			"the service behind the gateway did not answer"))
		return
	}
	defer resp.Body.Close()

	for _, h := range []string{
		"Content-Type", "Set-Cookie", "Location", "Retry-After",
		"Idempotent-Replayed", "Cache-Control",
	} {
		for _, v := range resp.Header.Values(h) {
			w.Header().Add(h, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, io.LimitReader(resp.Body, 8<<20))
}

func tooMany(w http.ResponseWriter, r *http.Request, retry time.Duration) {
	if retry < time.Second {
		retry = time.Second
	}
	w.Header().Set("Retry-After", strconv.Itoa(int(retry.Seconds())))
	apperr.Write(w, r, apperr.New(apperr.RateLimited, "rate limit exceeded; retry later"))
}

func bearerToken(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if len(h) > 7 && strings.EqualFold(h[:7], "bearer ") {
		return strings.TrimSpace(h[7:])
	}
	return ""
}

// clientIP is the principal the rate limits are keyed on. The direct peer is
// the answer unless that peer is a configured proxy; only then are the
// forwarded headers believed. The configured edge header wins, because that
// edge overwrites it; X-Forwarded-For is read from the right, every line of
// it, skipping hops this process trusts, so a client cannot prepend an address
// of its choosing.
func (g *Gateway) clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	peer, err := netip.ParseAddr(host)
	if err != nil {
		return host
	}
	if !g.trusted(peer) {
		return peer.String()
	}
	if name := g.cfg.ClientIPHeader; name != "" {
		if claimed, err := netip.ParseAddr(strings.TrimSpace(r.Header.Get(name))); err == nil {
			return claimed.String()
		}
	}
	forwarded := strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ",")
	for i := len(forwarded) - 1; i >= 0; i-- {
		hop, err := netip.ParseAddr(strings.TrimSpace(forwarded[i]))
		if err != nil || g.trusted(hop) {
			continue
		}
		return hop.String()
	}
	return peer.String()
}

func (g *Gateway) trusted(ip netip.Addr) bool {
	for _, prefix := range g.cfg.TrustedProxies {
		if prefix.Contains(ip) {
			return true
		}
	}
	return false
}

// ParseTrustedProxies reads a comma-separated list of CIDRs (or bare
// addresses, treated as single hosts). An empty value trusts no proxy.
func ParseTrustedProxies(raw string) ([]netip.Prefix, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	parts := strings.Split(raw, ",")
	prefixes := make([]netip.Prefix, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if prefix, err := netip.ParsePrefix(part); err == nil {
			prefixes = append(prefixes, prefix)
			continue
		}
		addr, err := netip.ParseAddr(part)
		if err != nil {
			return nil, fmt.Errorf("%q is neither an address nor a CIDR", part)
		}
		prefixes = append(prefixes, netip.PrefixFrom(addr, addr.BitLen()))
	}
	if len(prefixes) == 0 {
		return nil, fmt.Errorf("no addresses in %q", raw)
	}
	return prefixes, nil
}

func emailFrom(body []byte) string {
	var v struct {
		Email string `json:"email"`
	}
	if err := json.Unmarshal(body, &v); err != nil {
		return ""
	}
	return v.Email
}
