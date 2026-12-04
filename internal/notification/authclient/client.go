// Package authclient asks the auth service who a user is. The notification
// service owns delivery state and no credentials, so the address is read over
// the wire, signed as this service (Article IX).
package authclient

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/donaina/echo/internal/platform/caller"
)

// Client reads users from auth.
type Client struct {
	base   *url.URL
	signer *caller.Signer
	http   *http.Client
}

// New returns a Client for baseURL.
func New(baseURL string, signer *caller.Signer) (*Client, error) {
	u, err := url.Parse(baseURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return nil, fmt.Errorf("auth client: %q is not a URL", baseURL)
	}
	return &Client{base: u, signer: signer, http: &http.Client{Timeout: 3 * time.Second}}, nil
}

// UserEmail returns the address a user id refers to.
func (c *Client) UserEmail(ctx context.Context, userID string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		c.base.String()+"/auth/users/"+url.PathEscape(userID), nil)
	if err != nil {
		return "", fmt.Errorf("auth client: build request: %w", err)
	}
	if err := c.signer.SetHeaders(req, caller.Identity{}); err != nil {
		return "", fmt.Errorf("auth client: sign request: %w", err)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("auth client: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("auth client: status %d", resp.StatusCode)
	}
	var user struct {
		Email string `json:"email"`
	}
	if err := json.Unmarshal(body, &user); err != nil {
		return "", fmt.Errorf("auth client: decode: %w", err)
	}
	if user.Email == "" {
		return "", fmt.Errorf("auth client: user has no email")
	}
	return user.Email, nil
}
