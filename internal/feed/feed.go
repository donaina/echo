// Package feed is the back office's read model (seam C, outbound). It consumes
// the platform's events into its own projection and serves them; it never
// reads another service's tables, and it is allowed to lag.
package feed

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/donaina/echo/internal/feed/feeddb"
	"github.com/donaina/echo/internal/platform/caller"
	apperr "github.com/donaina/echo/internal/platform/errors"
	"github.com/donaina/echo/internal/platform/events"
)

// ConsumerNames are this service's inbox identities, one per stream.
const (
	TransferConsumer = "feed-transfer"
	WalletConsumer   = "feed-wallet"
)

// Event is one projected event as the feed serves it.
type Event struct {
	Cursor        int64           `json:"cursor"`
	EventID       string          `json:"event_id"`
	Type          string          `json:"type"`
	OccurredAt    time.Time       `json:"occurred_at"`
	TenantID      string          `json:"tenant_id"`
	CorrelationID string          `json:"correlation_id"`
	CausationID   *string         `json:"causation_id,omitempty"`
	PartitionKey  string          `json:"partition_key"`
	SchemaRef     string          `json:"schema_ref"`
	Data          json.RawMessage `json:"data"`
}

// Store is the projection's own database.
type Store struct {
	pool *pgxpool.Pool
	q    *feeddb.Queries
}

// NewStore returns a Store over pool.
func NewStore(pool *pgxpool.Pool) *Store { return &Store{pool: pool, q: feeddb.New(pool)} }

// Consume projects one event, once. The inbox row and the projection commit
// together, so a redelivered event changes nothing.
func (s *Store) Consume(ctx context.Context, consumer string, env events.Envelope) (bool, error) {
	created := false
	err := pgx.BeginFunc(ctx, s.pool, func(db pgx.Tx) error {
		q := s.q.WithTx(db)
		n, err := q.ClaimInbox(ctx, feeddb.ClaimInboxParams{ConsumerName: consumer, EventID: env.EventID})
		if err != nil {
			return err
		}
		if n == 0 {
			return nil
		}
		payload, err := json.Marshal(env)
		if err != nil {
			return err
		}
		rows, err := q.InsertProjectedEvent(ctx, feeddb.InsertProjectedEventParams{
			EventID: env.EventID, Type: env.Type, OccurredAt: pgTime(env.OccurredAt),
			TenantID: env.TenantID, CorrelationID: env.CorrelationID,
			CausationID: nilIfEmpty(env.CausationID), PartitionKey: env.PartitionKey,
			SchemaRef: env.SchemaRef, Payload: payload,
		})
		if err != nil {
			return err
		}
		created = rows > 0
		return nil
	})
	if err != nil {
		return false, fmt.Errorf("feed: consume: %w", err)
	}
	return created, nil
}

// Page is one page of the feed.
type Page struct {
	Items      []Event
	NextCursor string
	AsOf       time.Time
}

// Events returns events after cursor, optionally filtered by type.
func (s *Store) Events(ctx context.Context, cursor string, types []string, limit int32) (Page, error) {
	after := int64(0)
	if cursor != "" {
		parsed, err := strconv.ParseInt(cursor, 10, 64)
		if err != nil || parsed < 0 {
			return Page{}, apperr.New(apperr.InvalidCursor, "cursor is not valid")
		}
		after = parsed
	}
	rows, err := s.q.EventsAfter(ctx, feeddb.EventsAfterParams{
		AfterCursor: after, TypeFilter: strings.Join(types, ","), RowLimit: limit + 1,
	})
	if err != nil {
		return Page{}, fmt.Errorf("feed: events: %w", err)
	}
	page := Page{AsOf: s.watermark(ctx)}
	for i, r := range rows {
		if int32(i) == limit {
			page.NextCursor = strconv.FormatInt(rows[i-1].Cursor, 10)
			break
		}
		page.Items = append(page.Items, eventFromRow(r))
	}
	return page, nil
}

// AccountEvents returns the projected events concerning one account.
func (s *Store) AccountEvents(ctx context.Context, accountID string, limit int32) ([]Event, error) {
	rows, err := s.q.EventsForAccount(ctx, feeddb.EventsForAccountParams{
		AccountID: accountID, RowLimit: limit,
	})
	if err != nil {
		return nil, fmt.Errorf("feed: account events: %w", err)
	}
	out := make([]Event, 0, len(rows))
	for _, r := range rows {
		out = append(out, eventFromRow(r))
	}
	return out, nil
}

func (s *Store) watermark(ctx context.Context) time.Time {
	ts, err := s.q.Watermark(ctx)
	if err != nil || !ts.Valid {
		return time.Now().UTC()
	}
	return ts.Time
}

func eventFromRow(r feeddb.ProjEvent) Event {
	var envelope events.Envelope
	_ = json.Unmarshal(r.Payload, &envelope)
	return Event{
		Cursor: r.Cursor, EventID: r.EventID, Type: r.Type, OccurredAt: r.OccurredAt.Time,
		TenantID: r.TenantID, CorrelationID: r.CorrelationID, CausationID: r.CausationID,
		PartitionKey: r.PartitionKey, SchemaRef: r.SchemaRef, Data: envelope.Data,
	}
}

// NewHTTPHandler serves the feed. Reading it needs feed:read — a partner's
// scope reads their own feed in Stage 9's expansion; for now an operator's.
func NewHTTPHandler(store *Store, verifier *caller.Verifier) http.Handler {
	mux := http.NewServeMux()
	read := verifier.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, _ := caller.From(r.Context())
		if !id.Has("feed:read") {
			apperr.Write(w, r, apperr.New(apperr.Forbidden, "this route requires feed:read"))
			return
		}
		serveEvents(store, w, r)
	}))
	mux.Handle("GET /feed/events", read)
	account := verifier.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, _ := caller.From(r.Context())
		if !id.Has("feed:read") {
			apperr.Write(w, r, apperr.New(apperr.Forbidden, "this route requires feed:read"))
			return
		}
		serveAccount(store, w, r)
	}))
	mux.Handle("GET /feed/wallets/{id}", account)
	return mux
}

func serveEvents(store *Store, w http.ResponseWriter, r *http.Request) {
	limit := int32(100)
	if raw := r.URL.Query().Get("limit"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 && n <= 500 {
			limit = int32(n)
		}
	}
	var types []string
	if raw := r.URL.Query().Get("types"); raw != "" {
		for _, t := range strings.Split(raw, ",") {
			if t = strings.TrimSpace(t); t != "" {
				types = append(types, t)
			}
		}
	}
	page, err := store.Events(r.Context(), r.URL.Query().Get("cursor"), types, limit)
	if err != nil {
		var appErr *apperr.Error
		if errors.As(err, &appErr) {
			apperr.Write(w, r, appErr)
			return
		}
		apperr.Write(w, r, apperr.Wrap(apperr.InternalError, err, "internal error"))
		return
	}
	items := page.Items
	if items == nil {
		items = []Event{}
	}
	writeJSON(w, map[string]any{
		"items": items, "next_cursor": page.NextCursor,
		"as_of": page.AsOf.Format(time.RFC3339Nano),
	})
}

func serveAccount(store *Store, w http.ResponseWriter, r *http.Request) {
	events, err := store.AccountEvents(r.Context(), r.PathValue("id"), 100)
	if err != nil {
		apperr.Write(w, r, apperr.Wrap(apperr.InternalError, err, "internal error"))
		return
	}
	if events == nil {
		events = []Event{}
	}
	writeJSON(w, map[string]any{"items": events, "as_of": store.watermark(r.Context()).Format(time.RFC3339Nano)})
}

// Handler projects events into the feed. It is the NATS consumer's function.
type Handler struct {
	store    *Store
	consumer string
	logger   interface {
		InfoContext(context.Context, string, ...any)
	}
}

// NewConsumerHandler returns a Handler for one stream's consumer.
func NewConsumerHandler(store *Store, consumer string, logger interface {
	InfoContext(context.Context, string, ...any)
}) *Handler {
	return &Handler{store: store, consumer: consumer, logger: logger}
}

// Handle projects one event.
func (h *Handler) Handle(ctx context.Context, env events.Envelope) error {
	created, err := h.store.Consume(ctx, h.consumer, env)
	if err != nil {
		return err
	}
	if created {
		h.logger.InfoContext(ctx, "event projected", "event", env.EventID, "type", env.Type)
	}
	return nil
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func pgTime(t time.Time) pgtype.Timestamptz {
	return pgtype.Timestamptz{Time: t, Valid: true}
}

func nilIfEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}
