package notification

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/donaina/echo/internal/notification/notificationdb"
)

// Notification is one message to one user.
type Notification struct {
	ID          string
	TenantID    string
	UserID      string
	Channel     string
	Template    string
	Payload     []byte
	Status      string
	Attempts    int32
	ProviderRef *string
	LastError   *string
	CreatedAt   time.Time
}

// Store is the notification service's database.
type Store struct {
	pool *pgxpool.Pool
	q    *notificationdb.Queries
}

// NewStore returns a Store over pool.
func NewStore(pool *pgxpool.Pool) *Store {
	return &Store{pool: pool, q: notificationdb.New(pool)}
}

// Consume atomically records the event as processed and queues its message.
// A duplicate event inserts nothing and queues nothing (the inbox rule).
func (s *Store) Consume(ctx context.Context, consumer, eventID string, n Notification) (bool, error) {
	created := false
	err := pgx.BeginFunc(ctx, s.pool, func(db pgx.Tx) error {
		q := s.q.WithTx(db)
		n1, err := q.ClaimInbox(ctx, notificationdb.ClaimInboxParams{
			ConsumerName: consumer,
			EventID:      eventID,
		})
		if err != nil {
			return err
		}
		if n1 == 0 {
			return nil // already processed: ack and move on
		}
		if _, err := q.CreateNotification(ctx, notificationdb.CreateNotificationParams{
			ID:       n.ID,
			TenantID: n.TenantID,
			UserID:   n.UserID,
			Channel:  n.Channel,
			Template: n.Template,
			Payload:  n.Payload,
		}); err != nil {
			return err
		}
		created = true
		return nil
	})
	if err != nil {
		return false, fmt.Errorf("notification: consume: %w", err)
	}
	return created, nil
}

// Due claims notifications that are ready to send.
func (s *Store) Due(ctx context.Context, limit int32) ([]Notification, error) {
	rows, err := s.q.DueNotifications(ctx, limit)
	if err != nil {
		return nil, fmt.Errorf("notification: claim due: %w", err)
	}
	out := make([]Notification, 0, len(rows))
	for _, r := range rows {
		out = append(out, Notification{
			ID: r.ID, TenantID: r.TenantID, UserID: r.UserID, Channel: r.Channel,
			Template: r.Template, Payload: r.Payload, Status: r.Status,
			Attempts: r.Attempts, ProviderRef: r.ProviderRef, LastError: r.LastError,
			CreatedAt: r.CreatedAt.Time,
		})
	}
	return out, nil
}

// Sent records a successful delivery.
func (s *Store) Sent(ctx context.Context, id, ref string) error {
	return s.q.MarkSent(ctx, notificationdb.MarkSentParams{ID: id, ProviderRef: &ref})
}

// Retry schedules the next attempt.
func (s *Store) Retry(ctx context.Context, id, cause string, after time.Duration) error {
	return s.q.MarkRetry(ctx, notificationdb.MarkRetryParams{
		ID: id, LastError: &cause, Column3: after.Milliseconds(),
	})
}

// Dead gives up on a notification; it stays visible for an operator.
func (s *Store) Dead(ctx context.Context, id, cause string) error {
	return s.q.MarkDead(ctx, notificationdb.MarkDeadParams{ID: id, LastError: &cause})
}

// List returns a user's recent notifications.
func (s *Store) List(ctx context.Context, userID string, limit int32) ([]Notification, error) {
	rows, err := s.q.ListNotifications(ctx, notificationdb.ListNotificationsParams{
		UserID: userID, Limit: limit,
	})
	if err != nil {
		return nil, fmt.Errorf("notification: list: %w", err)
	}
	out := make([]Notification, 0, len(rows))
	for _, r := range rows {
		out = append(out, Notification{
			ID: r.ID, TenantID: r.TenantID, UserID: r.UserID, Channel: r.Channel,
			Template: r.Template, Payload: r.Payload, Status: r.Status,
			Attempts: r.Attempts, ProviderRef: r.ProviderRef, LastError: r.LastError,
			CreatedAt: r.CreatedAt.Time,
		})
	}
	return out, nil
}

// OptedOut reports whether the user refused this channel. Transactional
// messages ignore it; it exists for the promotional kinds that follow.
func (s *Store) OptedOut(ctx context.Context, userID, channel string) (bool, error) {
	opted, err := s.q.OptedOut(ctx, notificationdb.OptedOutParams{UserID: userID, Channel: channel})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return false, fmt.Errorf("notification: preference: %w", err)
	}
	return opted, nil
}
