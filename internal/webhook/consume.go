package webhook

import (
	"context"
	"encoding/json"
	"log/slog"

	"github.com/donaina/echo/internal/platform/events"
)

// ConsumerName is this service's inbox identity.
const ConsumerName = "webhook"

// Handler turns an event into one delivery per interested subscription.
type Handler struct {
	store  *Store
	logger *slog.Logger
}

// NewHandler returns a Handler.
func NewConsumerHandler(store *Store, logger *slog.Logger) *Handler {
	return &Handler{store: store, logger: logger}
}

// Handle is the consumer's function. The payload stored is the envelope
// exactly as published: a partner receives the same document every internal
// consumer sees.
func (h *Handler) Handle(ctx context.Context, env events.Envelope) error {
	subs, err := h.store.Interested(ctx, env.Type)
	if err != nil {
		return err
	}
	if len(subs) == 0 {
		// Nobody asked for this type. Record it so a replay does not create
		// deliveries for events that were already seen.
		payload, _ := json.Marshal(env)
		_, err := h.store.RecordEvent(ctx, ConsumerName, env.EventID, nil, env.Type, payload)
		return err
	}
	payload, err := json.Marshal(env)
	if err != nil {
		return err
	}
	n, err := h.store.RecordEvent(ctx, ConsumerName, env.EventID, subs, env.Type, payload)
	if err != nil {
		return err
	}
	h.logger.InfoContext(ctx, "event queued for delivery", "event", env.EventID,
		"type", env.Type, "deliveries", n)
	return nil
}
