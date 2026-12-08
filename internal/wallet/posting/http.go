package posting

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"
)

// HTTP is the adapter for a core banking system that accepts the posting
// contract in reference/api.md: a business operation at
// POST /internal/posting/operations, idempotent on the idempotency key, and a
// status enquiry at GET /internal/posting/operations/{reference}.
//
// Fineract and the local CBA differ in their own request shapes; each wraps
// this contract, and which one is deployed is configuration, not code.
type HTTP struct {
	base  *url.URL
	token string
	http  *http.Client
}

// NewHTTP returns an adapter for baseURL. The token is presented as a bearer;
// an institution that wants mTLS supplies it through the transport instead.
func NewHTTP(baseURL, token string, timeout time.Duration) (*HTTP, error) {
	u, err := url.Parse(baseURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return nil, fmt.Errorf("posting: %q is not a URL", baseURL)
	}
	if timeout <= 0 {
		// Shorter than the saga's patience, so the caller always gets a
		// decision rather than a hang.
		timeout = 10 * time.Second
	}
	return &HTTP{base: u, token: token, http: &http.Client{Timeout: timeout}}, nil
}

type coreResponse struct {
	Status        string    `json:"status"`
	CoreReference string    `json:"core_reference"`
	Code          string    `json:"code"`
	Detail        string    `json:"detail"`
	BookedAt      time.Time `json:"booked_at"`
}

// Post sends one business operation.
func (h *HTTP) Post(ctx context.Context, op Operation) (Result, error) {
	body, err := json.Marshal(op)
	if err != nil {
		return Result{}, fmt.Errorf("posting: encode operation: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		h.base.String()+"/internal/posting/operations", bytes.NewReader(body))
	if err != nil {
		return Result{}, fmt.Errorf("posting: build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", op.IdempotencyKey)
	if h.token != "" {
		req.Header.Set("Authorization", "Bearer "+h.token)
	}
	return h.do(req)
}

// Enquire asks what happened to an operation whose outcome was unknown.
func (h *HTTP) Enquire(ctx context.Context, referenceNumber string) (Result, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		h.base.String()+"/internal/posting/operations/"+url.PathEscape(referenceNumber), nil)
	if err != nil {
		return Result{}, fmt.Errorf("posting: build enquiry: %w", err)
	}
	if h.token != "" {
		req.Header.Set("Authorization", "Bearer "+h.token)
	}
	return h.do(req)
}

func (h *HTTP) do(req *http.Request) (Result, error) {
	resp, err := h.http.Do(req)
	if err != nil {
		// A transport failure is Unknown: the operation may have applied.
		return Result{Status: Unknown, Detail: err.Error()}, nil
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return Result{Status: Unknown, Detail: "response could not be read"}, nil
	}

	var body coreResponse
	_ = json.Unmarshal(raw, &body)
	switch body.Status {
	case "posted":
		return Result{Status: Posted, CoreRef: body.CoreReference, BookedAt: body.BookedAt}, nil
	case "rejected":
		return Result{Status: Rejected, CoreRef: body.CoreReference, Code: body.Code, Detail: body.Detail}, nil
	case "unknown":
		return Result{Status: Unknown, Detail: body.Detail}, nil
	}
	// An unmapped answer is Unknown, never Rejected: reading a success as a
	// failure costs money; reading a failure as unknown costs a query.
	return Result{Status: Unknown,
		Detail: fmt.Sprintf("unmapped core response: status %d", resp.StatusCode)}, nil
}
