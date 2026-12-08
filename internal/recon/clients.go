package recon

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

// Payment is one movement the platform posted, as reconciliation reads it
// from the wallet over the wire.
type Payment struct {
	ReferenceNumber string
	AccountID       string
	AmountMinor     int64
	Currency        string
	Status          string
}

// CoreEntry is one booking the core reports on its statement.
type CoreEntry struct {
	ReferenceNumber string
	AmountMinor     int64
	Currency        string
}

// Payments is where reconciliation reads what the platform asked the core to
// book. It talks to the wallet; it never reads the wallet's database.
type Payments interface {
	Between(ctx context.Context, from, to time.Time, currency string) ([]Payment, error)
}

// Statement is where reconciliation reads what the core says it booked.
type Statement interface {
	Day(ctx context.Context, day time.Time, currency string) ([]CoreEntry, error)
}

// WalletClient reads postings from the wallet's internal API.
type WalletClient struct {
	base   *url.URL
	signer *caller.Signer
	http   *http.Client
}

// NewWalletClient returns a client for baseURL, signing as recon.
func NewWalletClient(baseURL string, signer *caller.Signer) (*WalletClient, error) {
	u, err := url.Parse(baseURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return nil, fmt.Errorf("recon: %q is not a URL", baseURL)
	}
	return &WalletClient{base: u, signer: signer, http: &http.Client{Timeout: 10 * time.Second}}, nil
}

// Between returns the postings for a date range.
func (c *WalletClient) Between(ctx context.Context, from, to time.Time, currency string) ([]Payment, error) {
	q := url.Values{}
	q.Set("from", from.Format("2006-01-02"))
	q.Set("to", to.Format("2006-01-02"))
	q.Set("currency", currency)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		c.base.String()+"/postings?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	// The wallet requires wallet:read; recon holds it as a service identity.
	if err := c.signer.SetHeaders(req, caller.Identity{Scopes: []string{"wallet:read"}}); err != nil {
		return nil, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("recon: wallet postings: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("recon: wallet postings: status %d", resp.StatusCode)
	}
	var out struct {
		Items []struct {
			ReferenceNumber string `json:"reference_number"`
			AccountID       string `json:"account_id"`
			AmountMinor     int64  `json:"amount_minor"`
			Currency        string `json:"currency"`
			Status          string `json:"status"`
		} `json:"items"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("recon: decode postings: %w", err)
	}
	payments := make([]Payment, 0, len(out.Items))
	for _, p := range out.Items {
		payments = append(payments, Payment{
			ReferenceNumber: p.ReferenceNumber, AccountID: p.AccountID,
			AmountMinor: p.AmountMinor, Currency: p.Currency, Status: p.Status,
		})
	}
	return payments, nil
}

// HTTPStatement reads the core's statement for a business date.
type HTTPStatement struct {
	base  *url.URL
	token string
	http  *http.Client
}

// NewHTTPStatement returns a statement source for baseURL.
func NewHTTPStatement(baseURL, token string) (*HTTPStatement, error) {
	u, err := url.Parse(baseURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return nil, fmt.Errorf("recon: %q is not a URL", baseURL)
	}
	return &HTTPStatement{base: u, token: token, http: &http.Client{Timeout: 10 * time.Second}}, nil
}

// Day returns the core's bookings for a date.
func (h *HTTPStatement) Day(ctx context.Context, day time.Time, currency string) ([]CoreEntry, error) {
	q := url.Values{}
	q.Set("value_date", day.Format("2006-01-02"))
	q.Set("currency", currency)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		h.base.String()+"/internal/statement?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	if h.token != "" {
		req.Header.Set("Authorization", "Bearer "+h.token)
	}
	resp, err := h.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("recon: core statement: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("recon: core statement: status %d", resp.StatusCode)
	}
	var out struct {
		Entries []struct {
			ReferenceNumber string `json:"reference_number"`
			AmountMinor     int64  `json:"amount_minor"`
			Currency        string `json:"currency"`
		} `json:"entries"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("recon: decode statement: %w", err)
	}
	entries := make([]CoreEntry, 0, len(out.Entries))
	for _, e := range out.Entries {
		entries = append(entries, CoreEntry{
			ReferenceNumber: e.ReferenceNumber, AmountMinor: e.AmountMinor, Currency: e.Currency,
		})
	}
	return entries, nil
}
