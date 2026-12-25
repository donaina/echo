package wallet

import (
	"encoding/json"
	"net/http"
	"strconv"
	"time"

	"github.com/donaina/echo/internal/ledger"
	"github.com/donaina/echo/internal/platform/caller"
	apperr "github.com/donaina/echo/internal/platform/errors"
	"github.com/donaina/echo/internal/platform/idempotency"
)

// NewHandler returns the wallet's internal HTTP face. Every route requires a
// verified caller identity: the gateway forwards a user, the transfer service
// forwards the user it acts for. Ownership is decided here, next to the
// money, not at the edge.
func NewHandler(svc *Service, verifier *caller.Verifier, idem *idempotency.Middleware) *http.ServeMux {
	h := &handler{svc: svc}
	mux := http.NewServeMux()
	guard := verifier.Middleware
	money := func(next http.Handler) http.Handler {
		if idem != nil {
			next = idem.Handler(next)
		}
		return guard(next)
	}
	mux.Handle("POST /wallets", guard(http.HandlerFunc(h.create)))
	// The back office's commands, every one audited. Only settling a refused
	// posting can move money, and only to undo what the core refused.
	mux.Handle("POST /commands/transfer/place-hold-for-review", money(http.HandlerFunc(h.placeReviewHold)))
	mux.Handle("POST /commands/transfer/release-review-hold", money(http.HandlerFunc(h.releaseReviewHold)))
	mux.Handle("POST /commands/statement/request", money(http.HandlerFunc(h.requestStatement)))
	mux.Handle("POST /commands/posting/settle-refused", money(http.HandlerFunc(h.settleRefused)))
	mux.Handle("GET /commands/posting/settle-refused/{id}", guard(http.HandlerFunc(h.refusedSettlement)))
	mux.Handle("POST /commands/posting/settle-refused/{id}/approve", money(http.HandlerFunc(h.approveRefused)))
	mux.Handle("GET /statements/{id}", guard(http.HandlerFunc(h.getStatement)))
	mux.Handle("POST /wallets/{id}/fund", money(http.HandlerFunc(h.fund)))
	mux.Handle("POST /wallets/{id}/withdraw", money(http.HandlerFunc(h.withdraw)))
	mux.Handle("POST /transfers/internal", money(http.HandlerFunc(h.transfer)))
	mux.Handle("GET /wallets/{id}", guard(http.HandlerFunc(h.wallet)))
	mux.Handle("POST /accounts/{id}/mapping", guard(http.HandlerFunc(h.setMapping)))
	mux.Handle("GET /postings", guard(http.HandlerFunc(h.postings)))
	mux.Handle("GET /rail/position", guard(http.HandlerFunc(h.railPosition)))
	mux.Handle("GET /wallets/{id}/entries", guard(http.HandlerFunc(h.entries)))
	mux.Handle("POST /rail/credits", money(http.HandlerFunc(h.railCredit)))
	mux.Handle("POST /holds", guard(http.HandlerFunc(h.placeHold)))
	mux.Handle("POST /holds/{id}/commit", guard(http.HandlerFunc(h.commit)))
	mux.Handle("POST /holds/{id}/capture", guard(http.HandlerFunc(h.capture)))
	mux.Handle("POST /holds/{id}/release", guard(http.HandlerFunc(h.release)))
	mux.Handle("POST /transactions/{id}/reverse", guard(http.HandlerFunc(h.reverse)))
	return mux
}

type handler struct {
	svc *Service
}

// actor is the verified identity of the request. The middleware guarantees it
// is present on every route.
func actor(r *http.Request) Actor {
	id, _ := caller.From(r.Context())
	return ActorFrom(id)
}

func correlation(r *http.Request) string { return caller.Correlation(r) }

type createWalletRequest struct {
	Currency string `json:"currency"`
}

type fundRequest struct {
	AmountMinor int64  `json:"amount_minor"`
	Currency    string `json:"currency"`
	SourceRef   string `json:"source_ref"`
	Reference   string `json:"reference"`
}

type withdrawRequest struct {
	AmountMinor    int64  `json:"amount_minor"`
	Currency       string `json:"currency"`
	DestinationRef string `json:"destination_ref"`
	Reference      string `json:"reference"`
}

type transferRequest struct {
	FromAccount string `json:"from_account"`
	ToAccount   string `json:"to_account"`
	AmountMinor int64  `json:"amount_minor"`
	Currency    string `json:"currency"`
	Reference   string `json:"reference"`
}

func (h *handler) create(w http.ResponseWriter, r *http.Request) {
	req, err := decode[createWalletRequest](w, r)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	account, err := h.svc.CreateWallet(r.Context(), actor(r), req.Currency)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, walletResponse{
		ID:               account.ID,
		Status:           string(account.Status),
		Currency:         account.Currency,
		LedgerBalance:    0,
		AvailableBalance: 0,
		OpenHolds:        0,
		CreatedAt:        account.CreatedAt,
	})
}

func (h *handler) fund(w http.ResponseWriter, r *http.Request) {
	req, err := decode[fundRequest](w, r)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	tx, err := h.svc.Fund(r.Context(), actor(r), FundCommand{
		WalletID:    r.PathValue("id"),
		AmountMinor: req.AmountMinor,
		Currency:    req.Currency,
		SourceRef:   req.SourceRef,
		Reference:   req.Reference,
	}, correlation(r))
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, movement(tx))
}

func (h *handler) withdraw(w http.ResponseWriter, r *http.Request) {
	req, err := decode[withdrawRequest](w, r)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	tx, err := h.svc.Withdraw(r.Context(), actor(r), WithdrawCommand{
		WalletID:       r.PathValue("id"),
		AmountMinor:    req.AmountMinor,
		Currency:       req.Currency,
		DestinationRef: req.DestinationRef,
		Reference:      req.Reference,
	}, correlation(r))
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, movement(tx))
}

func (h *handler) transfer(w http.ResponseWriter, r *http.Request) {
	req, err := decode[transferRequest](w, r)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	tx, err := h.svc.Transfer(r.Context(), actor(r), TransferCommand(req), correlation(r))
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, movement(tx))
}

func (h *handler) wallet(w http.ResponseWriter, r *http.Request) {
	view, err := h.svc.Wallet(r.Context(), actor(r), r.PathValue("id"))
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, walletResponse{
		ID:               view.Account.ID,
		Status:           string(view.Account.Status),
		Currency:         view.Account.Currency,
		LedgerBalance:    int64(view.LedgerBalance),
		AvailableBalance: int64(view.AvailableBalance),
		OpenHolds:        int64(view.LedgerBalance - view.AvailableBalance),
		CreatedAt:        view.Account.CreatedAt,
	})
}

func (h *handler) entries(w http.ResponseWriter, r *http.Request) {
	limit := 0
	if raw := r.URL.Query().Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil {
			apperr.Write(w, r, validation("limit", "must be an integer"))
			return
		}
		limit = n
	}
	page, err := h.svc.Entries(r.Context(), actor(r), r.PathValue("id"), r.URL.Query().Get("cursor"), limit)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	items := make([]entryResponse, 0, len(page.Items))
	for _, e := range page.Items {
		items = append(items, entryResponse{
			ID:            e.ID,
			TransactionID: e.TransactionID,
			OperationType: string(e.OperationType),
			DeltaMinor:    int64(e.DeltaMinor),
			Currency:      e.Currency,
			Reference:     e.Reference,
			Counterparty:  e.Counterparty,
			CreatedAt:     e.CreatedAt,
		})
	}
	writeJSON(w, http.StatusOK, entriesResponse{
		Items:      items,
		NextCursor: page.NextCursor,
		HasMore:    page.HasMore,
	})
}

func (h *handler) railPosition(w http.ResponseWriter, r *http.Request) {
	from, err := time.Parse("2006-01-02", r.URL.Query().Get("date"))
	if err != nil {
		apperr.Write(w, r, validation("date", "must be YYYY-MM-DD"))
		return
	}
	id, _ := caller.From(r.Context())
	if !id.Has("wallet:read") {
		apperr.Write(w, r, apperr.New(apperr.Forbidden, "reading the rail position requires wallet:read"))
		return
	}
	net, err := h.svc.store.RailNetBetween(r.Context(), from, from.Add(24*time.Hour), r.URL.Query().Get("currency"))
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"date": from.Format("2006-01-02"), "currency": r.URL.Query().Get("currency"),
		"net_minor": net,
	})
}

type reviewHoldRequest struct {
	AccountID   string `json:"account_id"`
	AmountMinor int64  `json:"amount_minor"`
	Currency    string `json:"currency"`
	Reference   string `json:"reference"`
	Reason      string `json:"reason"`
}

type releaseReviewRequest struct {
	HoldID string `json:"hold_id"`
	Reason string `json:"reason"`
}

type statementRequest struct {
	AccountID string `json:"account_id"`
	From      string `json:"from"`
	To        string `json:"to"`
	Reason    string `json:"reason"`
}

func (h *handler) placeReviewHold(w http.ResponseWriter, r *http.Request) {
	req, err := decode[reviewHoldRequest](w, r)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	hold, err := h.svc.PlaceReviewHold(r.Context(), actor(r), ReviewHoldCommand(req))
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, holdBody(hold))
}

func (h *handler) releaseReviewHold(w http.ResponseWriter, r *http.Request) {
	req, err := decode[releaseReviewRequest](w, r)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	hold, err := h.svc.ReleaseReviewHold(r.Context(), actor(r), req.HoldID, req.Reason)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, holdBody(hold))
}

func (h *handler) requestStatement(w http.ResponseWriter, r *http.Request) {
	req, err := decode[statementRequest](w, r)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	from, err := time.Parse("2006-01-02", req.From)
	if err != nil {
		apperr.Write(w, r, validation("from", "must be YYYY-MM-DD"))
		return
	}
	to, err := time.Parse("2006-01-02", req.To)
	if err != nil {
		apperr.Write(w, r, validation("to", "must be YYYY-MM-DD"))
		return
	}
	// The range is inclusive of the requested last day; internally it is an
	// exclusive upper bound, and the response subtracts the day back.
	statement, err := h.svc.RequestStatement(r.Context(), actor(r), req.AccountID, from, to.AddDate(0, 0, 1), req.Reason)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	writeJSON(w, http.StatusAccepted, statementBody(statement))
}

func (h *handler) getStatement(w http.ResponseWriter, r *http.Request) {
	statement, err := h.svc.Statement(r.Context(), actor(r), r.PathValue("id"))
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, statementBody(statement))
}

func statementBody(s Statement) map[string]any {
	return map[string]any{
		"id": s.ID, "account_id": s.AccountID, "status": s.Status,
		"from": s.From.Format("2006-01-02"), "to": s.To.AddDate(0, 0, -1).Format("2006-01-02"),
		"totals": s.Totals,
	}
}

type settleRefusedRequest struct {
	Reference string `json:"reference_number"`
	Outcome   string `json:"outcome"`
	Reason    string `json:"reason"`
	Evidence  string `json:"evidence"`
}

func (h *handler) settleRefused(w http.ResponseWriter, r *http.Request) {
	req, err := decode[settleRefusedRequest](w, r)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	out, err := h.svc.SettleRefused(r.Context(), actor(r), SettleRefusedCommand(req))
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, settlementBody(out))
}

func (h *handler) refusedSettlement(w http.ResponseWriter, r *http.Request) {
	out, err := h.svc.RefusedSettlement(r.Context(), actor(r), r.PathValue("id"))
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, settlementBody(out))
}

func (h *handler) approveRefused(w http.ResponseWriter, r *http.Request) {
	req, err := decode[struct {
		Reason string `json:"reason"`
	}](w, r)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	out, err := h.svc.ApproveRefused(r.Context(), actor(r), r.PathValue("id"), req.Reason, correlation(r))
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, settlementBody(out))
}

func settlementBody(s RefusedSettlement) map[string]any {
	return map[string]any{
		"id": s.ID, "reference_number": s.Reference, "account_id": s.AccountID,
		"operation_type": s.OperationType, "amount_minor": s.AmountMinor, "currency": s.Currency,
		"outcome": s.Outcome, "reason": s.Reason, "evidence": s.Evidence, "status": s.Status,
		"proposed_by": s.ProposedBy, "approved_by": s.ApprovedBy,
		"reversal_id": s.ReversalID, "account_status": s.AccountStatus, "created_at": s.CreatedAt,
	}
}

type mappingRequest struct {
	CoreAccountRef string `json:"core_account_ref"`
	CoreProduct    string `json:"core_product"`
}

func (h *handler) setMapping(w http.ResponseWriter, r *http.Request) {
	req, err := decode[mappingRequest](w, r)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	m, err := h.svc.SetMapping(r.Context(), actor(r), r.PathValue("id"), req.CoreAccountRef, req.CoreProduct)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{
		"payments_account_id": m.PaymentsAccountID,
		"core_account_ref":    m.CoreAccountRef,
		"core_product":        m.CoreProduct,
		"status":              m.Status,
	})
}

func (h *handler) postings(w http.ResponseWriter, r *http.Request) {
	from, err := time.Parse("2006-01-02", r.URL.Query().Get("from"))
	if err != nil {
		apperr.Write(w, r, validation("from", "must be YYYY-MM-DD"))
		return
	}
	to, err := time.Parse("2006-01-02", r.URL.Query().Get("to"))
	if err != nil {
		apperr.Write(w, r, validation("to", "must be YYYY-MM-DD"))
		return
	}
	rows, err := h.svc.Postings(r.Context(), actor(r), from, to, r.URL.Query().Get("currency"))
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	items := make([]map[string]any, 0, len(rows))
	for _, p := range rows {
		items = append(items, map[string]any{
			"id": p.ID, "reference_number": p.ReferenceNumber,
			"transaction_id": p.TransactionID, "operation_type": p.OperationType,
			"account_id": p.AccountID, "amount_minor": p.AmountMinor,
			"currency": p.Currency, "value_date": p.ValueDate.Format("2006-01-02"),
			"status": p.Status, "core_ref": p.CoreRef,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

type railCreditRequest struct {
	AccountID        string `json:"account_id"`
	AmountMinor      int64  `json:"amount_minor"`
	Currency         string `json:"currency"`
	Instruction      string `json:"instruction_id"`
	Reference        string `json:"reference"`
	FallbackSuspense bool   `json:"fallback_to_suspense"`
	ValueDate        string `json:"value_date"`
}

func (h *handler) railCredit(w http.ResponseWriter, r *http.Request) {
	req, err := decode[railCreditRequest](w, r)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	tx, err := h.svc.CreditFromRail(r.Context(), actor(r), RailCreditCommand(req), correlation(r))
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	body := movement(tx)
	// The transfer service needs to know whether the money reached the named
	// account or was routed to suspense.
	credited := ""
	for _, e := range tx.Entries {
		if e.DeltaMinor > 0 {
			credited = e.AccountID
		}
	}
	writeJSON(w, http.StatusCreated, struct {
		movementResponse
		CreditedAccountID string `json:"credited_account_id"`
	}{body, credited})
}

type holdRequest struct {
	HoldID      string `json:"hold_id"`
	AccountID   string `json:"account_id"`
	AmountMinor int64  `json:"amount_minor"`
	Currency    string `json:"currency"`
	Reference   string `json:"reference"`
	TTLSeconds  int64  `json:"ttl_seconds"`
}

type releaseRequest struct {
	Reason string `json:"reason"`
}

type reverseRequest struct {
	Reason string `json:"reason"`
}

func (h *handler) placeHold(w http.ResponseWriter, r *http.Request) {
	req, err := decode[holdRequest](w, r)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	hold, err := h.svc.PlaceHold(r.Context(), actor(r), HoldCommand{
		HoldID:      req.HoldID,
		AccountID:   req.AccountID,
		AmountMinor: req.AmountMinor,
		Currency:    req.Currency,
		Reference:   req.Reference,
		TTL:         time.Duration(req.TTLSeconds) * time.Second,
	})
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, holdBody(hold))
}

type captureRequest struct {
	Destination string `json:"destination"`
	ValueDate   string `json:"value_date"`
}

func (h *handler) commit(w http.ResponseWriter, r *http.Request) {
	hold, err := h.svc.CommitHold(r.Context(), actor(r), r.PathValue("id"))
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, holdBody(hold))
}

func (h *handler) capture(w http.ResponseWriter, r *http.Request) {
	req := captureRequest{Destination: r.URL.Query().Get("destination")}
	// The body is optional, but one that cannot be read is refused: falling
	// back to the defaults would pay the wrong account on the wrong day.
	if r.ContentLength != 0 {
		decoded, err := decode[captureRequest](w, r)
		if err != nil {
			apperr.Write(w, r, err)
			return
		}
		req = decoded
	}
	hold, tx, err := h.svc.Capture(r.Context(), actor(r), r.PathValue("id"), req.Destination, req.ValueDate)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, captureResponse{Hold: holdBody(hold), Transaction: movement(tx)})
}

func (h *handler) release(w http.ResponseWriter, r *http.Request) {
	// The body is optional; an empty one is a release with no note.
	_, _ = decode[releaseRequest](w, r)
	hold, err := h.svc.Release(r.Context(), actor(r), r.PathValue("id"))
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, holdBody(hold))
}

func (h *handler) reverse(w http.ResponseWriter, r *http.Request) {
	req, err := decode[reverseRequest](w, r)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	tx, err := h.svc.Reverse(r.Context(), actor(r), r.PathValue("id"), req.Reason, correlation(r))
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, movement(tx))
}

type holdResponse struct {
	ID            string    `json:"id"`
	AccountID     string    `json:"account_id"`
	AmountMinor   int64     `json:"amount_minor"`
	Currency      string    `json:"currency"`
	Reference     string    `json:"reference,omitempty"`
	Status        string    `json:"status"`
	TransactionID *string   `json:"transaction_id,omitempty"`
	ExpiresAt     time.Time `json:"expires_at"`
	// CommittedAt is set once the hold no longer expires.
	CommittedAt *time.Time `json:"committed_at,omitempty"`
	CreatedAt   time.Time  `json:"created_at"`
}

type captureResponse struct {
	Hold        holdResponse     `json:"hold"`
	Transaction movementResponse `json:"transaction"`
}

func holdBody(h ledger.Hold) holdResponse {
	return holdResponse{
		ID:            h.ID,
		AccountID:     h.AccountID,
		AmountMinor:   int64(h.AmountMinor),
		Currency:      h.Currency,
		Reference:     h.Reference,
		Status:        string(h.Status),
		TransactionID: h.TransactionID,
		ExpiresAt:     h.ExpiresAt,
		CommittedAt:   h.CommittedAt,
		CreatedAt:     h.CreatedAt,
	}
}

type walletResponse struct {
	ID               string    `json:"id"`
	Status           string    `json:"status"`
	Currency         string    `json:"currency"`
	LedgerBalance    int64     `json:"ledger_balance"`
	AvailableBalance int64     `json:"available_balance"`
	OpenHolds        int64     `json:"open_holds"`
	CreatedAt        time.Time `json:"created_at"`
}

type movementResponse struct {
	TransactionID string    `json:"transaction_id"`
	Status        string    `json:"status"`
	OperationType string    `json:"operation_type"`
	AmountMinor   int64     `json:"amount_minor"`
	Currency      string    `json:"currency"`
	Reference     string    `json:"reference,omitempty"`
	OccurredAt    time.Time `json:"occurred_at"`
	ValueDate     string    `json:"value_date"`
}

type entryResponse struct {
	ID            string    `json:"id"`
	TransactionID string    `json:"transaction_id"`
	OperationType string    `json:"operation_type"`
	DeltaMinor    int64     `json:"delta_minor"`
	Currency      string    `json:"currency"`
	Reference     string    `json:"reference,omitempty"`
	Counterparty  string    `json:"counterparty,omitempty"`
	CreatedAt     time.Time `json:"created_at"`
}

type entriesResponse struct {
	Items      []entryResponse `json:"items"`
	NextCursor string          `json:"next_cursor,omitempty"`
	HasMore    bool            `json:"has_more"`
}

func movement(tx ledger.Transaction) movementResponse {
	return movementResponse{
		TransactionID: tx.ID,
		Status:        string(tx.Status),
		OperationType: string(tx.OperationType),
		AmountMinor:   amountOf(tx),
		Currency:      currencyOf(tx),
		Reference:     tx.Reference,
		OccurredAt:    tx.OccurredAt,
		ValueDate:     tx.ValueDate.Format("2006-01-02"),
	}
}

// amountOf is the moved amount: every leg carries the same magnitude.
func amountOf(tx ledger.Transaction) int64 {
	for _, e := range tx.Entries {
		if e.DeltaMinor > 0 {
			return int64(e.DeltaMinor)
		}
	}
	if len(tx.Entries) > 0 {
		return int64(-tx.Entries[0].DeltaMinor)
	}
	return 0
}

func currencyOf(tx ledger.Transaction) string {
	if len(tx.Entries) == 0 {
		return ""
	}
	return tx.Entries[0].Currency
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
