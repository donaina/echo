package transfer

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"net/http"
	"strconv"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/donaina/echo/internal/platform/caller"
	apperr "github.com/donaina/echo/internal/platform/errors"
)

// WalletRail credits a wallet from the rail's settlement position. The
// transfer service signs as itself; the wallet credits once per instruction.
type WalletRail interface {
	RailCredit(ctx context.Context, accountID string, amount int64, currency, instruction, reference string, fallbackSuspense bool, valueDate time.Time) (creditedAccountID string, err error)
}

// RailAPI is the switch's side of the transfer service: inbound instructions
// and settlement cycles.
type RailAPI struct {
	store  *Store
	wallet WalletRail
	token  string
	logger interface {
		InfoContext(context.Context, string, ...any)
		WarnContext(context.Context, string, ...any)
		ErrorContext(context.Context, string, ...any)
	}
}

// NewRailAPI returns the rail-facing API.
func NewRailAPI(store *Store, wallet WalletRail, token string, logger interface {
	InfoContext(context.Context, string, ...any)
	WarnContext(context.Context, string, ...any)
	ErrorContext(context.Context, string, ...any)
}) *RailAPI {
	return &RailAPI{store: store, wallet: wallet, token: token, logger: logger}
}

// RequireToken is the switch's credential. In production the switch is
// authenticated by mTLS or an IP allowlist; the shared bearer is the local
// stand-in and has no default.
func (a *RailAPI) RequireToken(next http.Handler) http.Handler {
	want := sha256.Sum256([]byte(a.token))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got := sha256.Sum256([]byte(r.Header.Get("Authorization")))
		if a.token == "" || subtle.ConstantTimeCompare(got[:], want[:]) != 1 {
			apperr.Write(w, r, apperr.New(apperr.Unauthenticated, "the rail credential is required"))
			return
		}
		next.ServeHTTP(w, r)
	})
}

type openSessionRequest struct {
	SessionID    string `json:"session_id"`
	BusinessDate string `json:"business_date"`
	CuthoffAt    string `json:"cutoff_at"`
}

// OpenSession accepts the switch's session announcement. A session we were
// never told about has no instructions; this is how it comes into being.
func (a *RailAPI) OpenSession(w http.ResponseWriter, r *http.Request) {
	req, err := decodeBody[openSessionRequest](w, r)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	day, err := time.Parse("2006-01-02", req.BusinessDate)
	if err != nil {
		apperr.Write(w, r, apperr.New(apperr.ValidationFailed, "business_date must be YYYY-MM-DD"))
		return
	}
	cutoff := day.Add(24 * time.Hour)
	if req.CuthoffAt != "" {
		if parsed, err := time.Parse(time.RFC3339, req.CuthoffAt); err == nil {
			cutoff = parsed
		}
	}
	session, err := a.store.EnsureSession(r.Context(), req.SessionID, day, day, cutoff)
	if err != nil {
		apperr.Write(w, r, apperr.Wrap(apperr.InternalError, err, "internal error"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{
		"session_id": session.ID, "state": session.State,
		"cutoff_at": session.CutoffAt.Format(time.RFC3339),
	})
}

type inboundRequest struct {
	SessionID     string `json:"session_id"`
	InstructionID string `json:"instruction_id"`
	AccountID     string `json:"account_id"`
	AmountMinor   int64  `json:"amount_minor"`
	Currency      string `json:"currency"`
	SenderAccount string `json:"sender_account"`
	Reference     string `json:"reference"`
}

// Inbound is the tightest path in the system: dedupe on the rail's identity,
// credit the wallet, record the event, respond — all before the switch's
// window closes, with no external call other than the wallet.
func (a *RailAPI) Inbound(w http.ResponseWriter, r *http.Request) {
	req, err := decodeBody[inboundRequest](w, r)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	if req.SessionID == "" || req.InstructionID == "" || req.AccountID == "" || req.AmountMinor <= 0 {
		apperr.Write(w, r, apperr.New(apperr.ValidationFailed,
			"session_id, instruction_id, account_id and a positive amount are required"))
		return
	}

	session, err := a.store.Session(r.Context(), req.SessionID)
	if err != nil {
		// The switch named a session we do not have: refuse rather than
		// invent one, so a misconfigured switch is visible.
		apperr.Write(w, r, apperr.New(apperr.Conflict, "unknown rail session "+req.SessionID))
		return
	}

	ins := RailInstruction{
		ID: ulid.Make().String(), SessionID: req.SessionID, Direction: "inbound",
		InstructionID: req.InstructionID, ReferenceNumber: req.Reference,
		AccountID: req.AccountID, DestinationAccount: req.SenderAccount,
		AmountMinor: req.AmountMinor, Currency: req.Currency, Status: "unknown",
	}
	recorded, duplicate, err := a.store.RecordInstruction(r.Context(), ins)
	if err != nil {
		apperr.Write(w, r, apperr.Wrap(apperr.DependencyUnavailable, err, "could not record the instruction"))
		return
	}
	if duplicate && (recorded.Status == "applied" || recorded.Status == "suspense") {
		// The switch delivered it before, and the credit stands: answer the
		// same success, credit nothing.
		writeJSON(w, http.StatusOK, map[string]string{
			"status": recorded.Status, "instruction_id": recorded.InstructionID,
		})
		return
	}

	// The switch is not a signed caller, so this service asserts its own
	// identity for the wallet call: it acts as itself, carrying the scope the
	// wallet requires for an inbound credit. It is booked on the session's
	// business date, which is the day the switch settles it on.
	walletCtx := caller.WithIdentity(r.Context(), caller.Identity{Scopes: []string{"wallet:internal"}})
	credited, err := a.wallet.RailCredit(walletCtx, req.AccountID, req.AmountMinor,
		req.Currency, req.InstructionID, req.Reference, true, session.BusinessDate)
	if err != nil {
		// Nothing is written as success: the switch retries, the identity
		// dedupes, and the credit is attempted again.
		a.logger.WarnContext(r.Context(), "inbound credit failed", "instruction", req.InstructionID, "err", err)
		apperr.Write(w, r, apperr.Wrap(apperr.DependencyUnavailable, err,
			"the inbound credit could not be booked; retry"))
		return
	}

	status := "applied"
	if credited != req.AccountID {
		status = "suspense" // the destination could not be credited; suspense holds it
	}
	// On a duplicate, the recorded row is the one to update: the new id was
	// never inserted.
	recorded.Status = status
	if err := a.store.RecordInboundApplied(r.Context(), recorded, "nip-"+req.InstructionID); err != nil {
		a.logger.ErrorContext(r.Context(), "record inbound", "instruction", req.InstructionID, "err", err)
		apperr.Write(w, r, apperr.Wrap(apperr.InternalError, err, "internal error"))
		return
	}
	a.logger.InfoContext(r.Context(), "inbound credited", "instruction", req.InstructionID, "status", status)
	writeJSON(w, http.StatusOK, map[string]string{
		"status": status, "instruction_id": req.InstructionID,
	})
}

type settleRequest struct {
	BusinessDate string `json:"business_date"`
	Currency     string `json:"currency"`
}

// Settle closes a day's position with the switch.
func (a *RailAPI) Settle(w http.ResponseWriter, r *http.Request) {
	req, err := decodeBody[settleRequest](w, r)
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
		currency = SettlementCurrency
	}
	cycle, err := a.store.SettleCycle(r.Context(), day, currency)
	if err != nil {
		apperr.Write(w, r, apperr.Wrap(apperr.InternalError, err, "internal error"))
		return
	}
	writeJSON(w, http.StatusCreated, cycleBody(cycle))
}

// Settlement returns one day's recorded cycle.
func (a *RailAPI) Settlement(w http.ResponseWriter, r *http.Request) {
	day, err := time.Parse("2006-01-02", r.URL.Query().Get("date"))
	if err != nil {
		apperr.Write(w, r, apperr.New(apperr.ValidationFailed, "date must be YYYY-MM-DD"))
		return
	}
	currency := r.URL.Query().Get("currency")
	if currency == "" {
		currency = SettlementCurrency
	}
	cycle, err := a.store.Cycle(r.Context(), day, currency)
	if err != nil {
		apperr.Write(w, r, apperr.New(apperr.NotFound, "no settlement cycle for that day"))
		return
	}
	writeJSON(w, http.StatusOK, cycleBody(cycle))
}

// Cycles lists settlement cycles, or only those closed since a given time.
func (a *RailAPI) Cycles(w http.ResponseWriter, r *http.Request) {
	limit := int32(50)
	if raw := r.URL.Query().Get("limit"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 && n <= 500 {
			limit = int32(n)
		}
	}
	var since time.Time
	if raw := r.URL.Query().Get("closed_since"); raw != "" {
		parsed, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			apperr.Write(w, r, apperr.New(apperr.ValidationFailed, "closed_since must be an RFC 3339 time"))
			return
		}
		since = parsed
	}
	cycles, err := a.store.Cycles(r.Context(), since, limit)
	if err != nil {
		apperr.Write(w, r, apperr.Wrap(apperr.InternalError, err, "internal error"))
		return
	}
	items := make([]map[string]any, 0, len(cycles))
	for _, c := range cycles {
		items = append(items, cycleBody(c))
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func cycleBody(c SettlementCycle) map[string]any {
	return map[string]any{
		"id": c.ID, "business_date": c.BusinessDate.Format("2006-01-02"),
		"currency": c.Currency, "inbound_minor": c.InboundMinor,
		"outbound_minor": c.OutboundMinor, "net_position_minor": c.NetPositionMinor,
		"closed_at": c.ClosedAt,
	}
}

func decodeBody[T any](w http.ResponseWriter, r *http.Request) (T, error) {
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
