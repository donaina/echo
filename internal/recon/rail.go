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

// Rail kinds, as the stage document names them.
const (
	RailSettlementMismatch = "rail-settlement-mismatch"
	UnmatchedOutbound      = "unmatched-outbound"
	UnmatchedInbound       = "unmatched-inbound"
	DuplicateCredit        = "duplicate-credit"
)

// Cycle is the position the transfer service recorded from the switch's own
// answers. A cycle whose instructions changed later is closed again, so its
// closing time says which version of the day this is.
type Cycle struct {
	BusinessDate     time.Time
	Currency         string
	NetPositionMinor int64
	ClosedAt         time.Time
}

// RailCycleSource reads the settlement cycle recorded for a business date, and
// the cycles closed since a time.
type RailCycleSource interface {
	ClosedSince(ctx context.Context, since time.Time) ([]Cycle, error)
	Cycle(ctx context.Context, day time.Time, currency string) (Cycle, error)
}

// RailLedger reads the rail settlement account's net movement from the ledger.
type RailLedger interface {
	RailNet(ctx context.Context, day time.Time, currency string) (int64, error)
}

// TransferClient reads settlement cycles from the transfer service.
type TransferClient struct {
	base   *url.URL
	signer *caller.Signer
	http   *http.Client
}

// NewTransferClient returns a client for baseURL.
func NewTransferClient(baseURL string, signer *caller.Signer) (*TransferClient, error) {
	u, err := url.Parse(baseURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return nil, fmt.Errorf("recon: %q is not a URL", baseURL)
	}
	return &TransferClient{base: u, signer: signer, http: &http.Client{Timeout: 10 * time.Second}}, nil
}

type cycleBody struct {
	BusinessDate     string    `json:"business_date"`
	Currency         string    `json:"currency"`
	NetPositionMinor int64     `json:"net_position_minor"`
	ClosedAt         time.Time `json:"closed_at"`
}

func (b cycleBody) cycle() (Cycle, error) {
	day, err := time.Parse(time.DateOnly, b.BusinessDate)
	if err != nil {
		return Cycle{}, fmt.Errorf("recon: settlement date: %w", err)
	}
	return Cycle{BusinessDate: day, Currency: b.Currency,
		NetPositionMinor: b.NetPositionMinor, ClosedAt: b.ClosedAt}, nil
}

// Cycle reads the recorded cycle for a day.
func (c *TransferClient) Cycle(ctx context.Context, day time.Time, currency string) (Cycle, error) {
	q := url.Values{}
	q.Set("date", day.Format("2006-01-02"))
	q.Set("currency", currency)
	var out cycleBody
	if err := c.get(ctx, "/rail/settlement", q, &out); err != nil {
		return Cycle{}, err
	}
	return out.cycle()
}

// ClosedSince reads the cycles closed, or closed again, since a time.
func (c *TransferClient) ClosedSince(ctx context.Context, since time.Time) ([]Cycle, error) {
	q := url.Values{}
	q.Set("closed_since", since.UTC().Format(time.RFC3339))
	q.Set("limit", "500")
	var out struct {
		Items []cycleBody `json:"items"`
	}
	if err := c.get(ctx, "/settlement/cycles", q, &out); err != nil {
		return nil, err
	}
	cycles := make([]Cycle, 0, len(out.Items))
	for _, item := range out.Items {
		cycle, err := item.cycle()
		if err != nil {
			return nil, err
		}
		cycles = append(cycles, cycle)
	}
	return cycles, nil
}

func (c *TransferClient) get(ctx context.Context, path string, q url.Values, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base.String()+path+"?"+q.Encode(), nil)
	if err != nil {
		return err
	}
	if err := c.signer.SetHeaders(req, caller.Identity{Scopes: []string{"transfer:read"}}); err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("recon: rail settlement: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("recon: rail settlement: status %d", resp.StatusCode)
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("recon: decode settlement: %w", err)
	}
	return nil
}

// WalletRail reads the rail account's net movement from the wallet.
type WalletRail struct {
	base   *url.URL
	signer *caller.Signer
	http   *http.Client
}

// NewWalletRail returns a client for baseURL.
func NewWalletRail(baseURL string, signer *caller.Signer) (*WalletRail, error) {
	u, err := url.Parse(baseURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return nil, fmt.Errorf("recon: %q is not a URL", baseURL)
	}
	return &WalletRail{base: u, signer: signer, http: &http.Client{Timeout: 10 * time.Second}}, nil
}

// RailNet reads the ledger side of a rail day.
func (w *WalletRail) RailNet(ctx context.Context, day time.Time, currency string) (int64, error) {
	q := url.Values{}
	q.Set("date", day.Format("2006-01-02"))
	q.Set("currency", currency)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		w.base.String()+"/rail/position?"+q.Encode(), nil)
	if err != nil {
		return 0, err
	}
	if err := w.signer.SetHeaders(req, caller.Identity{Scopes: []string{"wallet:read"}}); err != nil {
		return 0, err
	}
	resp, err := w.http.Do(req)
	if err != nil {
		return 0, fmt.Errorf("recon: wallet rail position: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("recon: wallet rail position: status %d", resp.StatusCode)
	}
	var out struct {
		NetMinor int64 `json:"net_minor"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return 0, fmt.Errorf("recon: decode rail position: %w", err)
	}
	return out.NetMinor, nil
}
