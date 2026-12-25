// Package walletclient is the transfer service's client for the wallet's
// internal API. Every call is idempotent at the wallet, which is why a
// transport error is retried rather than parked.
package walletclient

import (
	"bytes"
	"context"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/donaina/echo/internal/platform/caller"
	"github.com/donaina/echo/internal/transfer"
)

// Client calls the wallet's internal API, signing each call as the transfer
// service acting for the user the saga belongs to.
type Client struct {
	base   *url.URL
	signer *caller.Signer
	http   *http.Client
}

// New returns a Client for baseURL.
func New(baseURL string, signer *caller.Signer) (*Client, error) {
	u, err := url.Parse(baseURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return nil, fmt.Errorf("wallet client: %q is not a URL", baseURL)
	}
	return &Client{base: u, signer: signer, http: &http.Client{Timeout: 5 * time.Second}}, nil
}

// Hold reserves money in the source wallet.
func (c *Client) Hold(ctx context.Context, holdID, accountID string, amount int64, currency, reference string, ttl time.Duration) error {
	return c.do(ctx, http.MethodPost, "/holds", map[string]any{
		"hold_id":      holdID,
		"account_id":   accountID,
		"amount_minor": amount,
		"currency":     currency,
		"reference":    reference,
		"ttl_seconds":  int64(ttl.Seconds()),
	}, nil)
}

// Commit stops the hold expiring, so the transfer may be sent. captured is
// true for a hold that was already captured.
func (c *Client) Commit(ctx context.Context, holdID string) (captured bool, err error) {
	var out struct {
		Status string `json:"status"`
	}
	if err := c.do(ctx, http.MethodPost, "/holds/"+holdID+"/commit", nil, &out); err != nil {
		return false, err
	}
	switch out.Status {
	case "open":
		return false, nil
	case "captured":
		return true, nil
	default:
		return false, fmt.Errorf("wallet: commit answered with hold status %q", out.Status)
	}
}

// Capture turns the hold into money movement on valueDate, or today if it is
// zero, and returns the transaction id.
func (c *Client) Capture(ctx context.Context, holdID, destination string, valueDate time.Time) (string, error) {
	var out struct {
		Transaction struct {
			TransactionID string `json:"transaction_id"`
		} `json:"transaction"`
	}
	body := map[string]string{}
	if destination != "" {
		body["destination"] = destination
	}
	if !valueDate.IsZero() {
		body["value_date"] = valueDate.Format(time.DateOnly)
	}
	if err := c.do(ctx, http.MethodPost, "/holds/"+holdID+"/capture", body, &out); err != nil {
		return "", err
	}
	if out.Transaction.TransactionID == "" {
		return "", fmt.Errorf("wallet: capture returned no transaction")
	}
	return out.Transaction.TransactionID, nil
}

// Release returns the reservation when the transfer was not applied.
func (c *Client) Release(ctx context.Context, holdID string) error {
	return c.do(ctx, http.MethodPost, "/holds/"+holdID+"/release",
		map[string]string{"reason": "transfer failed"}, nil)
}

// Reverse compensates a capture. An already-reversed transaction is success:
// the reversal is idempotent by the original's unique reversal link.
func (c *Client) Reverse(ctx context.Context, transactionID, reason string) error {
	err := c.do(ctx, http.MethodPost, "/transactions/"+transactionID+"/reverse",
		map[string]string{"reason": reason}, nil)
	var rej *transfer.Rejection
	if stderrors.As(err, &rej) && rej.Code == "conflict" {
		return nil
	}
	return err
}

func (c *Client) do(ctx context.Context, method, path string, body, out any) error {
	var reader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("wallet: encode request: %w", err)
		}
		reader = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base.String()+path, reader)
	if err != nil {
		return fmt.Errorf("wallet: build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	id, _ := caller.From(ctx)
	if err := c.signer.SetHeaders(req, id); err != nil {
		return fmt.Errorf("wallet: sign request: %w", err)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("wallet: %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("wallet: read response: %w", err)
	}

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		if out != nil && len(data) > 0 {
			if err := json.Unmarshal(data, out); err != nil {
				return fmt.Errorf("wallet: decode response: %w", err)
			}
		}
		return nil
	}

	var problem struct {
		Code   string `json:"code"`
		Detail string `json:"detail"`
	}
	_ = json.Unmarshal(data, &problem)
	switch {
	case resp.StatusCode >= 500:
		// The wallet is idempotent; a retry is safe.
		return fmt.Errorf("wallet: %s %s: status %d", method, path, resp.StatusCode)
	case problem.Code == "request_in_progress":
		return fmt.Errorf("wallet: %s %s: request in progress", method, path)
	case problem.Code == "":
		// Not the wallet's own answer: a proxy, or a wallet too old to know
		// the route. It decides nothing about the transfer.
		return fmt.Errorf("wallet: %s %s: status %d with no code", method, path, resp.StatusCode)
	default:
		return &transfer.Rejection{Code: problem.Code, Detail: problem.Detail}
	}
}

// RailCredit books an inbound rail payment into a wallet. The instruction id
// is the idempotency key, so a duplicate delivery credits once. valueDate is
// the business date the switch settles it on.
func (c *Client) RailCredit(ctx context.Context, accountID string, amount int64, currency, instruction, reference string, fallbackSuspense bool, valueDate time.Time) (string, error) {
	var out struct {
		CreditedAccountID string `json:"credited_account_id"`
	}
	err := c.doWithKey(ctx, http.MethodPost, "/rail/credits", instruction, map[string]any{
		"account_id":           accountID,
		"amount_minor":         amount,
		"currency":             currency,
		"instruction_id":       instruction,
		"reference":            reference,
		"fallback_to_suspense": fallbackSuspense,
		"value_date":           valueDate.Format(time.DateOnly),
	}, &out)
	if err != nil {
		return "", err
	}
	if out.CreditedAccountID == "" {
		return "", fmt.Errorf("wallet: rail credit returned no account")
	}
	return out.CreditedAccountID, nil
}

// doWithKey is do with an Idempotency-Key, for the wallet's money routes.
func (c *Client) doWithKey(ctx context.Context, method, path, key string, body, out any) error {
	var reader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("wallet: encode request: %w", err)
		}
		reader = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base.String()+path, reader)
	if err != nil {
		return fmt.Errorf("wallet: build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", key)
	id, _ := caller.From(ctx)
	if err := c.signer.SetHeaders(req, id); err != nil {
		return fmt.Errorf("wallet: sign request: %w", err)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("wallet: %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("wallet: read response: %w", err)
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		if out != nil && len(data) > 0 {
			return json.Unmarshal(data, out)
		}
		return nil
	}
	var problem struct {
		Code   string `json:"code"`
		Detail string `json:"detail"`
	}
	_ = json.Unmarshal(data, &problem)
	if resp.StatusCode >= 500 {
		return fmt.Errorf("wallet: %s %s: status %d", method, path, resp.StatusCode)
	}
	return &transfer.Rejection{Code: problem.Code, Detail: problem.Detail}
}
