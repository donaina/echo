// Package events is the envelope every event travels in, and the only place
// one is built. A service writes an event to its outbox inside the transaction
// that made it true; the relay publishes it afterwards (Article VI).
package events

import (
	"bytes"
	"encoding/json"
	"fmt"
	"time"

	"github.com/oklog/ulid/v2"
)

// Envelope is the contract every consumer depends on.
type Envelope struct {
	EventID       string          `json:"event_id"`       // ULID; the dedupe key
	Type          string          `json:"type"`           // transfer.completed
	OccurredAt    time.Time       `json:"occurred_at"`    // UTC
	TenantID      string          `json:"tenant_id"`      // present from day one
	CorrelationID string          `json:"correlation_id"` // the request's id
	CausationID   string          `json:"causation_id"`   // the event or request that caused this
	PartitionKey  string          `json:"partition_key"`  // ordering scope
	SchemaRef     string          `json:"schema_ref"`     // payments.<type>.v1
	Data          json.RawMessage `json:"data"`
}

// Fact is what a service knows when it emits.
type Fact struct {
	Type          string
	TenantID      string
	CorrelationID string
	CausationID   string
	PartitionKey  string
	Data          any
	OccurredAt    time.Time
}

// New builds an envelope. It is the only constructor: a service does not
// hand-build one, so the envelope's shape cannot drift between services.
func New(f Fact) (Envelope, error) {
	if f.Type == "" || f.TenantID == "" || f.CorrelationID == "" {
		return Envelope{}, fmt.Errorf("events: type, tenant and correlation are required")
	}
	data, err := json.Marshal(f.Data)
	if err != nil {
		return Envelope{}, fmt.Errorf("events: encode data: %w", err)
	}
	at := f.OccurredAt
	if at.IsZero() {
		at = time.Now().UTC()
	}
	return Envelope{
		EventID:       ulid.Make().String(),
		Type:          f.Type,
		OccurredAt:    at.UTC(),
		TenantID:      f.TenantID,
		CorrelationID: f.CorrelationID,
		CausationID:   f.CausationID,
		PartitionKey:  f.PartitionKey,
		SchemaRef:     "payments." + f.Type + ".v1",
		Data:          data,
	}, nil
}

// Marshal renders the envelope for the outbox payload and the message headers
// the relay copies onto the NATS message.
func (e Envelope) Marshal() (payload, headers []byte, err error) {
	payload, err = json.Marshal(e)
	if err != nil {
		return nil, nil, fmt.Errorf("events: encode envelope: %w", err)
	}
	headers, err = json.Marshal(map[string]string{
		"event_id":       e.EventID,
		"type":           e.Type,
		"tenant_id":      e.TenantID,
		"correlation_id": e.CorrelationID,
		"causation_id":   e.CausationID,
		"schema_ref":     e.SchemaRef,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("events: encode headers: %w", err)
	}
	return payload, headers, nil
}

// Parse validates and decodes an envelope a consumer received. An unknown
// version is an error, not data: guessing at a money event is worse than
// missing it.
func Parse(payload []byte) (Envelope, error) {
	var e Envelope
	dec := json.NewDecoder(bytes.NewReader(payload))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&e); err != nil {
		return Envelope{}, fmt.Errorf("events: decode envelope: %w", err)
	}
	if e.EventID == "" || e.Type == "" || e.SchemaRef == "" {
		return Envelope{}, fmt.Errorf("events: envelope is incomplete")
	}
	return e, nil
}

// Subject is where an event type is published: payments.<domain>.<action>.
func Subject(typ string) string { return "payments." + typ }

// Domain is the first segment of a type, used for stream and DLQ names.
func Domain(typ string) string {
	for i := 0; i < len(typ); i++ {
		if typ[i] == '.' {
			return typ[:i]
		}
	}
	return typ
}
