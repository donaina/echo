package transfer

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/donaina/echo/internal/platform/caller"
	apperr "github.com/donaina/echo/internal/platform/errors"
	"github.com/donaina/echo/internal/platform/idempotency"
)

// Tenant is the single tenant this release serves (ADR 0007).
const Tenant = "t_main"

var currencyCode = regexp.MustCompile(`^[A-Z]{3}$`)

// Service validates a transfer request and opens its saga.
type Service struct {
	store       *Store
	destination Destination
	wake        func()
}

// NewService returns a Service. destination is asked before an operator's
// settlement is applied. wake is called when a saga has work, so the worker
// starts on it without waiting for the poll.
func NewService(store *Store, destination Destination, wake func()) *Service {
	return &Service{store: store, destination: destination, wake: wake}
}

// CreateCommand is one transfer instruction.
type CreateCommand struct {
	FromAccount string
	Destination string
	AmountMinor int64
	Currency    string
	Reference   string
}

// Create opens a saga and returns it in the received state. The subject is
// the user who owns the source wallet; the transfer service records it and
// forwards it to the wallet on every step.
func (s *Service) Create(ctx context.Context, cmd CreateCommand, callerID caller.Identity, correlationID string) (Saga, error) {
	by := callerID.Subject
	from, err := requireID("from_account", cmd.FromAccount)
	if err != nil {
		return Saga{}, err
	}
	destination := strings.TrimSpace(cmd.Destination)
	if destination == "" {
		return Saga{}, validation("destination", "must not be empty")
	}
	if cmd.AmountMinor <= 0 {
		return Saga{}, validation("amount_minor", "must be a positive number of minor units")
	}
	if !currencyCode.MatchString(cmd.Currency) {
		return Saga{}, validation("currency", "must be a three-letter ISO 4217 code")
	}
	if strings.TrimSpace(by) == "" {
		return Saga{}, apperr.New(apperr.Forbidden, "a transfer must name the user it is for")
	}

	saga, err := s.store.Create(ctx, ulid.Make().String(), Tenant, by, correlationID, Request{
		FromAccount: from,
		Destination: destination,
		AmountMinor: cmd.AmountMinor,
		Currency:    cmd.Currency,
		Reference:   strings.TrimSpace(cmd.Reference),
	})
	if err != nil {
		return Saga{}, err
	}
	if s.wake != nil {
		s.wake()
	}
	return saga, nil
}

// Get returns one saga. Its owner, or a caller with transfer:read, may see it.
func (s *Service) Get(ctx context.Context, id string, callerID caller.Identity) (Saga, error) {
	id, err := requireID("transfer_id", id)
	if err != nil {
		return Saga{}, err
	}
	saga, err := s.store.Get(ctx, id)
	if err != nil {
		return Saga{}, err
	}
	if saga.CreatedBy != callerID.Subject && !callerID.Has("transfer:read") {
		return Saga{}, apperr.New(apperr.Forbidden, "the caller may not read this transfer")
	}
	return saga, nil
}

// NewHandler returns the transfer service's internal HTTP face.
func NewHandler(svc *Service, verifier *caller.Verifier, idem *idempotency.Middleware, rail *RailAPI) *http.ServeMux {
	h := &handler{svc: svc}
	mux := http.NewServeMux()
	guard := verifier.Middleware
	money := func(next http.Handler) http.Handler {
		if idem != nil {
			next = idem.Handler(next)
		}
		return guard(next)
	}
	mux.Handle("POST /transfers", money(http.HandlerFunc(h.create)))
	mux.Handle("GET /transfers/{id}", guard(http.HandlerFunc(h.get)))
	mux.Handle("POST /commands/dispute/register", money(http.HandlerFunc(h.registerDispute)))
	mux.Handle("POST /commands/transfer/settle-unknown", money(http.HandlerFunc(h.proposeSettlement)))
	mux.Handle("POST /commands/transfer/settle-unknown/{id}/approve", money(http.HandlerFunc(h.approveSettlement)))
	mux.Handle("GET /commands/transfer/settle-unknown/{id}", guard(http.HandlerFunc(h.getSettlement)))
	mux.Handle("GET /disputes/{id}", guard(http.HandlerFunc(h.getDispute)))
	if rail != nil {
		// The switch is not a platform service: it presents the rail
		// credential, not a signed caller assertion.
		mux.Handle("POST /rail/sessions", rail.RequireToken(http.HandlerFunc(rail.OpenSession)))
		mux.Handle("POST /rail/inbound", rail.RequireToken(http.HandlerFunc(rail.Inbound)))
		mux.Handle("POST /settlement/cycles", guard(requireScope("command:execute", http.HandlerFunc(rail.Settle))))
		mux.Handle("GET /settlement/cycles", guard(requireScope("transfer:read", http.HandlerFunc(rail.Cycles))))
		mux.Handle("GET /rail/settlement", guard(requireScope("transfer:read", http.HandlerFunc(rail.Settlement))))
	}
	return mux
}

// requireScope refuses a caller whose identity lacks scope.
func requireScope(scope string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, _ := caller.From(r.Context())
		if !id.Has(scope) {
			apperr.Write(w, r, apperr.New(apperr.Forbidden, "this route requires "+scope))
			return
		}
		next.ServeHTTP(w, r)
	})
}

type handler struct {
	svc *Service
}

type disputeRequest struct {
	CaseRef        string   `json:"case_ref"`
	UserID         string   `json:"user_id"`
	Reason         string   `json:"reason"`
	TransactionIDs []string `json:"transaction_ids"`
}

func (h *handler) registerDispute(w http.ResponseWriter, r *http.Request) {
	req, err := decode[disputeRequest](w, r)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	id, _ := caller.From(r.Context())
	dispute, err := h.svc.RegisterDispute(r.Context(), id, req.CaseRef, req.UserID, req.Reason, req.TransactionIDs)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, disputeBody(dispute))
}

func (h *handler) getDispute(w http.ResponseWriter, r *http.Request) {
	id, _ := caller.From(r.Context())
	if !id.Has("command:execute") {
		apperr.Write(w, r, apperr.New(apperr.Forbidden, "reading a dispute requires command:execute"))
		return
	}
	dispute, err := h.svc.store.Dispute(r.Context(), r.PathValue("id"))
	if err != nil {
		apperr.Write(w, r, apperr.New(apperr.NotFound, "no such dispute"))
		return
	}
	writeJSON(w, http.StatusOK, disputeBody(dispute))
}

func disputeBody(d Dispute) map[string]any {
	return map[string]any{
		"id": d.ID, "case_ref": d.CaseRef, "user_id": d.UserID,
		"transaction_ids": d.TransactionIDs, "reason": d.Reason,
		"status": d.Status, "opened_by": d.OpenedBy, "created_at": d.CreatedAt,
	}
}

type proposeRequest struct {
	TransferID string `json:"transfer_id"`
	SessionID  string `json:"session_id"`
	Outcome    string `json:"outcome"`
	Reason     string `json:"reason"`
	Evidence   string `json:"evidence"`
}

func (h *handler) proposeSettlement(w http.ResponseWriter, r *http.Request) {
	req, err := decode[proposeRequest](w, r)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	id, _ := caller.From(r.Context())
	p, err := h.svc.ProposeSettlement(r.Context(), id, ProposeCommand(req))
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, proposalBody(p))
}

func (h *handler) approveSettlement(w http.ResponseWriter, r *http.Request) {
	req, err := decode[struct {
		Reason string `json:"reason"`
	}](w, r)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	id, _ := caller.From(r.Context())
	p, err := h.svc.ApproveSettlement(r.Context(), id, r.PathValue("id"), req.Reason)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, proposalBody(p))
}

func (h *handler) getSettlement(w http.ResponseWriter, r *http.Request) {
	id, _ := caller.From(r.Context())
	p, err := h.svc.Settlement(r.Context(), id, r.PathValue("id"))
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, proposalBody(p))
}

func proposalBody(p Proposal) map[string]any {
	return map[string]any{
		"id": p.ID, "transfer_id": p.TransferID, "session_id": p.SessionID,
		"outcome": p.Outcome, "reason": p.Reason, "evidence": p.Evidence,
		"status": p.Status, "proposed_by": p.ProposedBy, "approved_by": p.ApprovedBy,
		"created_at": p.CreatedAt,
	}
}

type createRequest struct {
	FromAccount string `json:"from_account"`
	Destination string `json:"destination"`
	AmountMinor int64  `json:"amount_minor"`
	Currency    string `json:"currency"`
	Reference   string `json:"reference"`
}

func (h *handler) create(w http.ResponseWriter, r *http.Request) {
	req, err := decode[createRequest](w, r)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	id, _ := caller.From(r.Context())
	saga, err := h.svc.Create(r.Context(), CreateCommand(req), id, caller.Correlation(r))
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	writeJSON(w, http.StatusAccepted, sagaBody(saga, true))
}

func (h *handler) get(w http.ResponseWriter, r *http.Request) {
	id, _ := caller.From(r.Context())
	saga, err := h.svc.Get(r.Context(), r.PathValue("id"), id)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, sagaBody(saga, false))
}

type sagaResponse struct {
	ID            string            `json:"id"`
	Status        string            `json:"status"`
	FromAccount   string            `json:"from_account,omitempty"`
	Destination   string            `json:"destination,omitempty"`
	AmountMinor   int64             `json:"amount_minor,omitempty"`
	Currency      string            `json:"currency,omitempty"`
	Reference     string            `json:"reference,omitempty"`
	FailureReason *string           `json:"failure_reason,omitempty"`
	RemoteRef     *string           `json:"remote_ref,omitempty"`
	CreatedAt     time.Time         `json:"created_at,omitempty"`
	Links         map[string]string `json:"links,omitempty"`
}

func sagaBody(s Saga, links bool) sagaResponse {
	out := sagaResponse{
		ID:            s.ID,
		Status:        s.State,
		FromAccount:   s.Request.FromAccount,
		Destination:   s.Request.Destination,
		AmountMinor:   s.Request.AmountMinor,
		Currency:      s.Request.Currency,
		Reference:     s.Request.Reference,
		FailureReason: s.FailureReason,
		RemoteRef:     s.RemoteRef,
		CreatedAt:     s.CreatedAt,
	}
	if links {
		out.Links = map[string]string{"self": "/transfers/" + s.ID}
	}
	return out
}

func requireID(field, raw string) (string, error) {
	id, err := ulid.Parse(strings.TrimSpace(raw))
	if err != nil {
		return "", validation(field, "must be a ULID")
	}
	return id.String(), nil
}

func validation(field, message string) error {
	return apperr.New(apperr.ValidationFailed, fmt.Sprintf("%s %s", field, message)).
		WithMeta("field", field)
}

func decode[T any](w http.ResponseWriter, r *http.Request) (T, error) {
	var v T
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&v); err != nil {
		return v, apperr.New(apperr.ValidationFailed,
			"the request body is not valid JSON for this endpoint")
	}
	return v, nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
