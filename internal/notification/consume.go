package notification

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"

	"github.com/oklog/ulid/v2"

	"github.com/donaina/echo/internal/platform/events"
)

// ConsumerName is this service's inbox identity: changing it reprocesses
// history, which is occasionally what an operator wants and never what a
// deploy should do by accident.
const ConsumerName = "notification"

// transferEvent is the part of a transfer event this service reads. It is a
// copy by design: the event is the contract, the transfer service's database
// is not.
type transferEvent struct {
	TransferID    string `json:"transfer_id"`
	FromAccount   string `json:"from_account"`
	Destination   string `json:"destination"`
	AmountMinor   int64  `json:"amount_minor"`
	Currency      string `json:"currency"`
	Reference     string `json:"reference"`
	UserID        string `json:"user_id"`
	FailureReason string `json:"failure_reason"`
}

// Handler turns transfer events into messages.
type Handler struct {
	store  *Store
	logger *slog.Logger
}

// NewHandler returns a Handler.
func NewHandler(store *Store, logger *slog.Logger) *Handler {
	return &Handler{store: store, logger: logger}
}

// Handle is the NATS consumer's function. It returns an error when the event
// cannot be turned into a message, which retries it and then dead-letters it.
func (h *Handler) Handle(ctx context.Context, env events.Envelope) error {
	var templateName string
	switch env.Type {
	case "transfer.completed":
		templateName = "transfer_receipt"
	case "transfer.failed":
		templateName = "transfer_failed"
	default:
		h.logger.DebugContext(ctx, "ignoring event", "type", env.Type)
		return nil
	}

	var e transferEvent
	if err := json.Unmarshal(env.Data, &e); err != nil {
		return fmt.Errorf("notification: decode %s: %w", env.Type, err)
	}
	if e.UserID == "" {
		return fmt.Errorf("notification: %s carries no user_id", env.Type)
	}

	params := MoneyParams(e.AmountMinor, e.Currency, e.Reference, e.Destination, e.TransferID)
	if templateName == "transfer_failed" {
		params["Reason"] = orDash(e.FailureReason)
	}
	payload, err := json.Marshal(params)
	if err != nil {
		return fmt.Errorf("notification: encode params: %w", err)
	}

	created, err := h.store.Consume(ctx, ConsumerName, env.EventID, Notification{
		ID:       ulid.Make().String(),
		TenantID: env.TenantID,
		UserID:   e.UserID,
		Channel:  "email",
		Template: templateName,
		Payload:  payload,
	})
	if err != nil {
		return err
	}
	if !created {
		h.logger.InfoContext(ctx, "event already processed", "event", env.EventID)
		return nil
	}
	h.logger.InfoContext(ctx, "notification queued", "event", env.EventID,
		"template", templateName, "correlation_id", env.CorrelationID)
	return nil
}
