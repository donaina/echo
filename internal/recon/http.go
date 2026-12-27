package recon

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"time"

	"github.com/donaina/echo/internal/platform/caller"
	apperr "github.com/donaina/echo/internal/platform/errors"
)

// NewHandler returns the recon service's HTTP face: runs to read, breaks to
// work. The operator scopes are recon:read and recon:resolve.
func NewHandler(svc *Service, verifier *caller.Verifier) http.Handler {
	h := &handler{svc: svc}
	mux := http.NewServeMux()
	read := scope(verifier, "recon:read", http.HandlerFunc(h.listRuns))
	mux.Handle("GET /recon/runs", read)
	mux.Handle("GET /recon/runs/{id}", scope(verifier, "recon:read", http.HandlerFunc(h.getRun)))
	mux.Handle("POST /recon/runs", scope(verifier, "recon:resolve", http.HandlerFunc(h.runNow)))
	mux.Handle("GET /recon/breaks", scope(verifier, "recon:read", http.HandlerFunc(h.listBreaks)))
	mux.Handle("GET /recon/breaks/{id}", scope(verifier, "recon:read", http.HandlerFunc(h.getBreak)))
	mux.Handle("POST /recon/breaks/{id}/assign", scope(verifier, "recon:resolve", http.HandlerFunc(h.assign)))
	mux.Handle("POST /recon/breaks/{id}/resolve", scope(verifier, "recon:resolve", http.HandlerFunc(h.resolve)))
	mux.Handle("POST /recon/breaks/{id}/note", scope(verifier, "recon:resolve", http.HandlerFunc(h.note)))
	return mux
}

func scope(verifier *caller.Verifier, required string, next http.Handler) http.Handler {
	return verifier.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, _ := caller.From(r.Context())
		if !id.Has(required) {
			apperr.Write(w, r, apperr.New(apperr.Forbidden, "this route requires "+required))
			return
		}
		next.ServeHTTP(w, r)
	}))
}

type handler struct {
	svc *Service
}

type runRequest struct {
	Kind         string `json:"kind"`
	BusinessDate string `json:"business_date"`
	Currency     string `json:"currency"`
	MinAmount    int64  `json:"min_amount_minor"`
}

func (h *handler) runNow(w http.ResponseWriter, r *http.Request) {
	req, err := decode[runRequest](w, r)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	day := time.Now().UTC().Truncate(24 * time.Hour)
	if req.BusinessDate != "" {
		parsed, err := time.Parse("2006-01-02", req.BusinessDate)
		if err != nil {
			apperr.Write(w, r, apperr.New(apperr.ValidationFailed, "business_date must be YYYY-MM-DD"))
			return
		}
		day = parsed
	}
	currency := req.Currency
	if currency == "" {
		currency = "NGN"
	}
	opts := RunOptions{Kind: req.Kind, BusinessDate: day, Currency: currency, MinAmount: req.MinAmount}
	var run Run
	if req.Kind == "rail-daily" {
		run, err = h.svc.RunRail(r.Context(), opts)
	} else {
		run, err = h.svc.Run(r.Context(), opts)
	}
	if err != nil {
		apperr.Write(w, r, apperr.Wrap(apperr.DependencyUnavailable, err, "reconciliation could not complete"))
		return
	}
	writeJSON(w, http.StatusCreated, runBody(run))
}

func (h *handler) listRuns(w http.ResponseWriter, r *http.Request) {
	runs, err := h.svc.store.Runs(r.Context(), 50)
	if err != nil {
		apperr.Write(w, r, apperr.Wrap(apperr.InternalError, err, "internal error"))
		return
	}
	items := make([]map[string]any, 0, len(runs))
	for _, run := range runs {
		items = append(items, runBody(run))
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (h *handler) getRun(w http.ResponseWriter, r *http.Request) {
	run, err := h.svc.store.Run(r.Context(), r.PathValue("id"))
	if err != nil {
		writeServiceError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, runBody(run))
}

func (h *handler) listBreaks(w http.ResponseWriter, r *http.Request) {
	breaks, err := h.svc.store.Breaks(r.Context(),
		r.URL.Query().Get("status"), r.URL.Query().Get("severity"), 100)
	if err != nil {
		apperr.Write(w, r, apperr.Wrap(apperr.InternalError, err, "internal error"))
		return
	}
	items := make([]map[string]any, 0, len(breaks))
	for _, b := range breaks {
		items = append(items, breakBody(b))
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (h *handler) getBreak(w http.ResponseWriter, r *http.Request) {
	b, err := h.svc.store.Break(r.Context(), r.PathValue("id"))
	if err != nil {
		writeServiceError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, breakBody(b))
}

type assignRequest struct {
	Assignee string `json:"assignee"`
}

func (h *handler) assign(w http.ResponseWriter, r *http.Request) {
	req, err := decode[assignRequest](w, r)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	id, _ := caller.From(r.Context())
	b, err := h.svc.Assign(r.Context(), r.PathValue("id"), id.Subject, req.Assignee)
	if err != nil {
		writeServiceError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, breakBody(b))
}

type resolveRequest struct {
	Note     string         `json:"note"`
	Evidence map[string]any `json:"evidence"`
}

func (h *handler) resolve(w http.ResponseWriter, r *http.Request) {
	req, err := decode[resolveRequest](w, r)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	id, _ := caller.From(r.Context())
	b, err := h.svc.Resolve(r.Context(), r.PathValue("id"), id.Subject, req.Note, req.Evidence)
	if err != nil {
		writeServiceError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, breakBody(b))
}

type noteRequest struct {
	Note string `json:"note"`
}

func (h *handler) note(w http.ResponseWriter, r *http.Request) {
	req, err := decode[noteRequest](w, r)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	id, _ := caller.From(r.Context())
	if err := h.svc.Note(r.Context(), r.PathValue("id"), id.Subject, req.Note); err != nil {
		writeServiceError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func runBody(run Run) map[string]any {
	body := map[string]any{
		"id": run.ID, "kind": run.Kind, "status": run.Status, "currency": run.Currency,
		"business_date": run.BusinessDate.Format("2006-01-02"),
		"started_at":    run.StartedAt,
		"matched":       run.Matched, "unmatched_payments": run.UnmatchedPayments,
		"unmatched_core": run.UnmatchedCore, "unexplained": run.Unexplained,
	}
	if run.FinishedAt != nil {
		body["finished_at"] = *run.FinishedAt
	}
	return body
}

func breakBody(b Break) map[string]any {
	body := map[string]any{
		"id": b.ID, "run_id": b.RunID, "kind": b.Kind, "severity": b.Severity,
		"account_ref": b.AccountRef, "reference_number": b.ReferenceNumber,
		"amount_minor": b.AmountMinor, "currency": b.Currency, "status": b.Status,
		"assigned_to": b.AssignedTo, "opened_at": b.OpenedAt,
	}
	if b.ResolvedAt != nil {
		body["resolved_at"] = *b.ResolvedAt
	}
	return body
}

// writeServiceError answers with err's own code. A fault of ours is logged,
// because the caller is told nothing about it.
func writeServiceError(w http.ResponseWriter, r *http.Request, err error) {
	if e := apperr.From(err); e.Status() >= http.StatusInternalServerError {
		slog.ErrorContext(r.Context(), "reconciliation request failed", "err", err)
	}
	apperr.Write(w, r, err)
}

func decode[T any](w http.ResponseWriter, r *http.Request) (T, error) {
	var v T
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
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
