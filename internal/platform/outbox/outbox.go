// Package outbox publishes the events a service wrote to its outbox table in
// the same transaction as the change they announce (Article VI). Delivery is
// at least once: a crash between publishing and marking republishes, and the
// message id is the event id, so JetStream drops the second copy.
package outbox

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

var (
	publishedTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "echo_outbox_published_total",
		Help: "Outbox events published to JetStream, by event type.",
	}, []string{"event_type"})

	oldestAge = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "echo_outbox_oldest_unpublished_seconds",
		Help: "Age of the oldest unpublished outbox event: the relay's health.",
	}, []string{"service"})
)

// Relay publishes the outbox table in pool's database, oldest first.
type Relay struct {
	pool    *pgxpool.Pool
	js      jetstream.JetStream
	logger  *slog.Logger
	service string

	BatchSize int           // events per database transaction
	MaxWait   time.Duration // the longest the poll sleeps
}

// NewRelay returns a Relay for the outbox table in pool's database.
func NewRelay(pool *pgxpool.Pool, js jetstream.JetStream, logger *slog.Logger, service string) *Relay {
	return &Relay{
		pool: pool, js: js, logger: logger, service: service,
		BatchSize: 100, MaxWait: 5 * time.Second,
	}
}

// message is one unpublished outbox row.
type message struct {
	Seq       string
	Subject   string
	Payload   []byte
	Headers   map[string]string
	EventID   string
	EventType string
	CreatedAt time.Time
}

// PublishBatch publishes up to BatchSize events and returns how many. The rows
// stay locked until commit, so a second relay never publishes them at the same
// time; a crash before commit republishes, which is why delivery is at least
// once.
func (r *Relay) PublishBatch(ctx context.Context) (int, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("outbox: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	rows, err := tx.Query(ctx, `
		SELECT id, event_type, payload, headers, created_at
		FROM outbox
		WHERE published_at IS NULL
		ORDER BY created_at, id
		LIMIT $1
		FOR UPDATE SKIP LOCKED`, r.BatchSize)
	if err != nil {
		return 0, fmt.Errorf("outbox: read: %w", err)
	}
	batch, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (message, error) {
		var m message
		var headers []byte
		if err := row.Scan(&m.Seq, &m.EventType, &m.Payload, &headers, &m.CreatedAt); err != nil {
			return m, err
		}
		m.Subject = "payments." + m.EventType
		if len(headers) > 0 {
			_ = json.Unmarshal(headers, &m.Headers)
		}
		m.EventID = m.Headers["event_id"]
		return m, nil
	})
	if err != nil {
		return 0, fmt.Errorf("outbox: scan: %w", err)
	}
	if len(batch) == 0 {
		r.age(ctx)
		return 0, nil
	}

	published := make([]string, 0, len(batch))
	var pubErr error
	for _, m := range batch {
		if pubErr = r.publish(ctx, m); pubErr != nil {
			break // stop here, so no event overtakes this one
		}
		published = append(published, m.Seq)
		publishedTotal.WithLabelValues(m.EventType).Inc()
	}
	if len(published) == 0 {
		return 0, pubErr
	}
	if _, err := tx.Exec(ctx,
		`UPDATE outbox SET published_at = now() WHERE id = ANY($1)`, published); err != nil {
		return 0, fmt.Errorf("outbox: mark published: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("outbox: commit: %w", err)
	}
	return len(published), pubErr
}

func (r *Relay) publish(ctx context.Context, m message) error {
	msg := &nats.Msg{Subject: m.Subject, Data: m.Payload, Header: nats.Header{}}
	for k, v := range m.Headers {
		msg.Header.Set(k, v)
	}
	opts := []jetstream.PublishOpt{}
	if m.EventID != "" {
		opts = append(opts, jetstream.WithMsgID(m.EventID))
	}
	if _, err := r.js.PublishMsg(ctx, msg, opts...); err != nil {
		return fmt.Errorf("outbox: publish %s: %w", m.EventID, err)
	}
	return nil
}

// Run publishes until ctx is canceled, waking on Postgres' notification or
// after a wait that backs off to MaxWait when there is nothing to do.
func (r *Relay) Run(ctx context.Context) {
	r.logger.Info("outbox relay started", "batch_size", r.BatchSize)
	wake := make(chan struct{}, 1)
	var wg sync.WaitGroup
	defer wg.Wait()
	wg.Add(1)
	go func() {
		defer wg.Done()
		r.listen(ctx, wake)
	}()

	const minWait = 50 * time.Millisecond
	wait := minWait
	for {
		n, err := r.PublishBatch(ctx)
		if err != nil && ctx.Err() == nil {
			r.logger.Warn("outbox: publish failed, will retry", "err", err)
		}
		if n >= r.BatchSize {
			wait = minWait
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-wake:
			wait = minWait
		case <-time.After(wait):
			wait = min(wait*2, r.MaxWait)
		}
	}
}

// listen turns the outbox trigger's NOTIFY into a wake-up. If the connection
// fails, Run keeps polling and this reconnects.
func (r *Relay) listen(ctx context.Context, wake chan<- struct{}) {
	for ctx.Err() == nil {
		err := r.waitForNotifications(ctx, wake)
		if ctx.Err() != nil {
			return
		}
		r.logger.Warn("outbox: listen failed, polling only", "err", err)
		select {
		case <-ctx.Done():
		case <-time.After(5 * time.Second):
		}
	}
}

func (r *Relay) waitForNotifications(ctx context.Context, wake chan<- struct{}) error {
	conn, err := r.pool.Acquire(ctx)
	if err != nil {
		return err
	}
	// A listening connection cannot return to the pool: it is ours for good.
	hijacked := conn.Hijack()
	defer func() { _ = hijacked.Close(context.Background()) }()

	if _, err := hijacked.Exec(ctx, "LISTEN outbox"); err != nil {
		return err
	}
	for {
		if _, err := hijacked.WaitForNotification(ctx); err != nil {
			return err
		}
		select {
		case wake <- struct{}{}:
		default: // a wake-up is already waiting
		}
	}
}

func (r *Relay) age(ctx context.Context) {
	var seconds float64
	err := r.pool.QueryRow(ctx, `
		SELECT COALESCE(EXTRACT(EPOCH FROM now() - min(created_at)), 0)::float8
		FROM outbox WHERE published_at IS NULL`).Scan(&seconds)
	if err == nil {
		oldestAge.WithLabelValues(r.service).Set(seconds)
	}
}
