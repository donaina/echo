package webhook

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/donaina/echo/internal/webhook/webhookdb"
)

// Subscription is a partner's endpoint and what it wants to hear about.
type Subscription struct {
	ID               string
	TenantID         string
	OwnerRef         string
	URL              string
	EventTypes       []string
	SecretCiphertext string
	Status           string
	CreatedAt        time.Time
}

// Delivery is one attempt-target: an event, for one subscription.
type Delivery struct {
	ID             string
	SubscriptionID string
	EventID        string
	EventType      string
	Payload        []byte
	Status         string
	Attempts       int32
	LastStatus     *int32
	LastError      *string
	CreatedAt      time.Time
}

// Store is the webhook service's database.
type Store struct {
	pool *pgxpool.Pool
	q    *webhookdb.Queries
}

// NewStore returns a Store over pool.
func NewStore(pool *pgxpool.Pool) *Store {
	return &Store{pool: pool, q: webhookdb.New(pool)}
}

// Subscribe creates a subscription with its encrypted secret.
func (s *Store) Subscribe(ctx context.Context, sub Subscription) (Subscription, error) {
	row, err := s.q.CreateSubscription(ctx, webhookdb.CreateSubscriptionParams{
		ID: sub.ID, TenantID: sub.TenantID, OwnerRef: sub.OwnerRef, Url: sub.URL,
		EventTypes: sub.EventTypes, SecretCiphertext: sub.SecretCiphertext,
	})
	if err != nil {
		return Subscription{}, fmt.Errorf("webhook: create subscription: %w", err)
	}
	return subscriptionFromRow(row), nil
}

// Subscription returns one subscription.
func (s *Store) Subscription(ctx context.Context, id string) (Subscription, error) {
	row, err := s.q.GetSubscription(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return Subscription{}, ErrNotFound
	}
	if err != nil {
		return Subscription{}, fmt.Errorf("webhook: get subscription: %w", err)
	}
	return subscriptionFromRow(row), nil
}

// Subscriptions returns a partner's subscriptions.
func (s *Store) Subscriptions(ctx context.Context, owner string) ([]Subscription, error) {
	rows, err := s.q.ListSubscriptions(ctx, owner)
	if err != nil {
		return nil, fmt.Errorf("webhook: list subscriptions: %w", err)
	}
	out := make([]Subscription, 0, len(rows))
	for _, r := range rows {
		out = append(out, subscriptionFromRow(r))
	}
	return out, nil
}

// RecordEvent writes one delivery per interested subscription, once per event.
// The inbox row and the deliveries commit together.
func (s *Store) RecordEvent(ctx context.Context, consumer, eventID string, subs []Subscription, eventType string, payload []byte) (int, error) {
	created := 0
	err := pgx.BeginFunc(ctx, s.pool, func(db pgx.Tx) error {
		q := s.q.WithTx(db)
		n, err := q.ClaimInbox(ctx, webhookdb.ClaimInboxParams{ConsumerName: consumer, EventID: eventID})
		if err != nil {
			return err
		}
		if n == 0 {
			return nil
		}
		for _, sub := range subs {
			rows, err := q.CreateDelivery(ctx, webhookdb.CreateDeliveryParams{
				ID:             newID(),
				SubscriptionID: sub.ID,
				EventID:        eventID,
				EventType:      eventType,
				Payload:        payload,
			})
			if err != nil {
				return err
			}
			created += int(rows)
		}
		return nil
	})
	if err != nil {
		return 0, fmt.Errorf("webhook: record event: %w", err)
	}
	return created, nil
}

// Interested returns the active subscriptions that asked for eventType.
func (s *Store) Interested(ctx context.Context, eventType string) ([]Subscription, error) {
	rows, err := s.q.SubscribedTo(ctx, eventType)
	if err != nil {
		return nil, fmt.Errorf("webhook: interested: %w", err)
	}
	out := make([]Subscription, 0, len(rows))
	for _, r := range rows {
		out = append(out, subscriptionFromRow(r))
	}
	return out, nil
}

// Due claims deliveries that are ready.
func (s *Store) Due(ctx context.Context, limit int32) ([]Delivery, error) {
	rows, err := s.q.DueDeliveries(ctx, limit)
	if err != nil {
		return nil, fmt.Errorf("webhook: claim due: %w", err)
	}
	out := make([]Delivery, 0, len(rows))
	for _, r := range rows {
		out = append(out, Delivery{
			ID: r.ID, SubscriptionID: r.SubscriptionID, EventID: r.EventID,
			EventType: r.EventType, Payload: r.Payload, Status: r.Status,
			Attempts: r.Attempts, LastStatus: r.LastStatus, LastError: r.LastError,
			CreatedAt: r.CreatedAt.Time,
		})
	}
	return out, nil
}

// Delivered records a 2xx.
func (s *Store) Delivered(ctx context.Context, id string, status int) error {
	return s.q.MarkDelivered(ctx, webhookdb.MarkDeliveredParams{ID: id, LastStatus: &[]int32{int32(status)}[0]})
}

// Retry schedules the next attempt.
func (s *Store) Retry(ctx context.Context, id string, status int, cause string, after time.Duration) error {
	return s.q.MarkDeliveryRetry(ctx, webhookdb.MarkDeliveryRetryParams{
		ID: id, LastStatus: &[]int32{int32(status)}[0], LastError: &cause,
		Column4: after.Milliseconds(),
	})
}

// Dead gives up on a delivery.
func (s *Store) Dead(ctx context.Context, id string, status int, cause string) error {
	return s.q.MarkDeliveryDead(ctx, webhookdb.MarkDeliveryDeadParams{
		ID: id, LastStatus: &[]int32{int32(status)}[0], LastError: &cause,
	})
}

// DeadIn24h counts the deliveries this subscription lost.
func (s *Store) DeadIn24h(ctx context.Context, subscriptionID string) (int64, error) {
	n, err := s.q.CountDeadDeliveries(ctx, subscriptionID)
	if err != nil {
		return 0, fmt.Errorf("webhook: count dead: %w", err)
	}
	return n, nil
}

// SetStatus changes a subscription's status.
func (s *Store) SetStatus(ctx context.Context, id, status string) error {
	return s.q.SetSubscriptionStatus(ctx, webhookdb.SetSubscriptionStatusParams{ID: id, Status: status})
}

// Requeue re-sends a subscription's deliveries in a date range.
func (s *Store) Requeue(ctx context.Context, subscriptionID string, from, to time.Time) (int64, error) {
	n, err := s.q.RequeueDeliveries(ctx, webhookdb.RequeueDeliveriesParams{
		SubscriptionID: subscriptionID,
		FromTime:       pgtypeTimestamptz(from),
		ToTime:         pgtypeTimestamptz(to),
	})
	if err != nil {
		return 0, fmt.Errorf("webhook: requeue: %w", err)
	}
	return n, nil
}

// Audit records an operator action.
func (s *Store) Audit(ctx context.Context, id, actor, action, subject string, detail []byte) error {
	return s.q.InsertAudit(ctx, webhookdb.InsertAuditParams{
		ID: id, Actor: actor, Action: action, Subject: subject, Detail: detail,
	})
}

func pgtypeTimestamptz(t time.Time) pgtype.Timestamptz {
	return pgtype.Timestamptz{Time: t, Valid: true}
}

func subscriptionFromRow(r webhookdb.Subscription) Subscription {
	return Subscription{
		ID: r.ID, TenantID: r.TenantID, OwnerRef: r.OwnerRef, URL: r.Url,
		EventTypes: r.EventTypes, SecretCiphertext: r.SecretCiphertext,
		Status: r.Status, CreatedAt: r.CreatedAt.Time,
	}
}
