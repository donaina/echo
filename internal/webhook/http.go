package webhook

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/donaina/echo/internal/platform/caller"
	apperr "github.com/donaina/echo/internal/platform/errors"
)

// ErrNotFound is a subscription id nobody owns.
var ErrNotFound = errors.New("subscription not found")

// Catalogued events a partner may subscribe to. An unknown type is refused at
// subscription time rather than silently never delivered.
var catalogued = map[string]bool{
	"transfer.completed": true,
	"transfer.failed":    true,
	"wallet.credited":    true,
	"wallet.debited":     true,
}

// Tenant is the single tenant this release serves.
const Tenant = "t_main"

// Service is the webhook service's domain.
type Service struct {
	store  *Store
	cipher *Cipher
	guard  *Guard
	now    func() time.Time
}

// NewService returns a Service.
func NewService(store *Store, cipher *Cipher, guard *Guard) *Service {
	return &Service{store: store, cipher: cipher, guard: guard, now: time.Now}
}

// SubscribeInput is a partner asking for events.
type SubscribeInput struct {
	URL        string
	EventTypes []string
}

// SubscribeResult carries the secret, which is shown once and never again.
type SubscribeResult struct {
	Subscription Subscription
	Secret       string
}

// Subscribe registers an endpoint.
func (s *Service) Subscribe(ctx context.Context, in SubscribeInput, owner string) (SubscribeResult, error) {
	if owner == "" {
		return SubscribeResult{}, apperr.New(apperr.Forbidden, "a partner context is required")
	}
	if len(in.EventTypes) == 0 {
		return SubscribeResult{}, fmt.Errorf("event_types must name at least one event")
	}
	for _, t := range in.EventTypes {
		if !catalogued[t] {
			return SubscribeResult{}, fmt.Errorf("%q is not a catalogued event", t)
		}
	}
	if err := s.guard.CheckURL(ctx, in.URL); err != nil {
		return SubscribeResult{}, err
	}
	secret, err := NewSecret()
	if err != nil {
		return SubscribeResult{}, err
	}
	encrypted, err := s.cipher.Encrypt(secret)
	if err != nil {
		return SubscribeResult{}, err
	}
	sub, err := s.store.Subscribe(ctx, Subscription{
		ID: ulid.Make().String(), TenantID: Tenant, OwnerRef: owner,
		URL: in.URL, EventTypes: in.EventTypes, SecretCiphertext: encrypted,
	})
	if err != nil {
		return SubscribeResult{}, err
	}
	return SubscribeResult{Subscription: sub, Secret: secret}, nil
}

// Replay re-queues a subscription's deliveries between two instants.
func (s *Service) Replay(ctx context.Context, id, actor string, from, to time.Time, reason string) (int64, error) {
	if reason == "" {
		return 0, fmt.Errorf("a reason is required")
	}
	if _, err := s.store.Subscription(ctx, id); err != nil {
		return 0, err
	}
	n, err := s.store.Requeue(ctx, id, from, to)
	if err != nil {
		return 0, err
	}
	detail, _ := json.Marshal(map[string]any{"from": from, "to": to, "reason": reason, "redelivered": n})
	if err := s.store.Audit(ctx, ulid.Make().String(), actor, "webhook.replay", id, detail); err != nil {
		return 0, err
	}
	return n, nil
}

// Disable stops deliveries for a subscription.
func (s *Service) Disable(ctx context.Context, id, actor, reason string) error {
	if reason == "" {
		return fmt.Errorf("a reason is required")
	}
	if _, err := s.store.Subscription(ctx, id); err != nil {
		return err
	}
	if err := s.store.SetStatus(ctx, id, "disabled"); err != nil {
		return err
	}
	detail, _ := json.Marshal(map[string]string{"reason": reason})
	return s.store.Audit(ctx, ulid.Make().String(), actor, "webhook.disable", id, detail)
}

// NewHandler returns the webhook service's HTTP face.
func NewHandler(svc *Service, verifier *caller.Verifier) http.Handler {
	h := &handler{svc: svc}
	mux := http.NewServeMux()
	guard := verifier.Middleware
	operator := func(next http.Handler) http.Handler {
		return guard(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			id, _ := caller.From(r.Context())
			if !id.Has("command:execute") {
				apperr.Write(w, r, apperr.New(apperr.Forbidden,
					"this route requires an operator's command:execute"))
				return
			}
			next.ServeHTTP(w, r)
		}))
	}
	mux.Handle("POST /webhooks/subscriptions", operator(http.HandlerFunc(h.subscribe)))
	mux.Handle("GET /webhooks/subscriptions", guard(http.HandlerFunc(h.list)))
	mux.Handle("POST /webhooks/subscriptions/{id}/replay", operator(http.HandlerFunc(h.replay)))
	mux.Handle("POST /webhooks/subscriptions/{id}/disable", operator(http.HandlerFunc(h.disable)))
	return mux
}

type handler struct {
	svc *Service
}

type subscribeRequest struct {
	URL        string   `json:"url"`
	EventTypes []string `json:"event_types"`
}

type subscriptionResponse struct {
	ID         string    `json:"id"`
	URL        string    `json:"url"`
	EventTypes []string  `json:"event_types"`
	Status     string    `json:"status"`
	Secret     string    `json:"secret,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
}

func (h *handler) subscribe(w http.ResponseWriter, r *http.Request) {
	req, err := decode[subscribeRequest](w, r)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	id, _ := caller.From(r.Context())
	res, err := h.svc.Subscribe(r.Context(), SubscribeInput(req), id.Subject)
	if err != nil {
		writeServiceError(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, subscriptionResponse{
		ID: res.Subscription.ID, URL: res.Subscription.URL,
		EventTypes: res.Subscription.EventTypes, Status: res.Subscription.Status,
		Secret: res.Secret, CreatedAt: res.Subscription.CreatedAt,
	})
}

func (h *handler) list(w http.ResponseWriter, r *http.Request) {
	id, _ := caller.From(r.Context())
	subs, err := h.svc.store.Subscriptions(r.Context(), id.Subject)
	if err != nil {
		writeServiceError(w, r, err)
		return
	}
	items := make([]subscriptionResponse, 0, len(subs))
	for _, s := range subs {
		items = append(items, subscriptionResponse{
			ID: s.ID, URL: s.URL, EventTypes: s.EventTypes,
			Status: s.Status, CreatedAt: s.CreatedAt,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

type replayRequest struct {
	From   time.Time `json:"from"`
	To     time.Time `json:"to"`
	Reason string    `json:"reason"`
}

func (h *handler) replay(w http.ResponseWriter, r *http.Request) {
	req, err := decode[replayRequest](w, r)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	if req.From.IsZero() || req.To.IsZero() || !req.To.After(req.From) {
		apperr.Write(w, r, apperr.New(apperr.ValidationFailed,
			"from and to must be RFC 3339 timestamps with to after from"))
		return
	}
	id, _ := caller.From(r.Context())
	n, err := h.svc.Replay(r.Context(), r.PathValue("id"), id.Subject, req.From, req.To, req.Reason)
	if err != nil {
		writeServiceError(w, r, err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"requeued": n})
}

type disableRequest struct {
	Reason string `json:"reason"`
}

func (h *handler) disable(w http.ResponseWriter, r *http.Request) {
	req, err := decode[disableRequest](w, r)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	id, _ := caller.From(r.Context())
	if err := h.svc.Disable(r.Context(), r.PathValue("id"), id.Subject, req.Reason); err != nil {
		writeServiceError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func writeServiceError(w http.ResponseWriter, r *http.Request, err error) {
	var appErr *apperr.Error
	if errors.As(err, &appErr) {
		apperr.Write(w, r, appErr)
		return
	}
	if errors.Is(err, ErrNotFound) {
		apperr.Write(w, r, apperr.New(apperr.NotFound, "no such subscription"))
		return
	}
	// A refused URL or an unknown event type is the caller's mistake.
	apperr.Write(w, r, apperr.New(apperr.ValidationFailed, err.Error()))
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

// Catalogued lists the event types a partner may subscribe to, sorted. It is
// read by the contract test that keeps this list and the events document in
// step.
func Catalogued() []string {
	out := make([]string, 0, len(catalogued))
	for t := range catalogued {
		out = append(out, t)
	}
	sort.Strings(out)
	return out
}
