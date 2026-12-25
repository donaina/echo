package notification

import (
	"context"
	"encoding/json"
	"log/slog"
	"math/rand/v2"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

var (
	sentTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "echo_notifications_sent_total",
		Help: "Notifications sent, by template and outcome.",
	}, []string{"template", "outcome"})
)

// They start at zero, so that an alert sees the first dead message increase one.
func init() {
	for _, template := range []string{"transfer_receipt", "transfer_failed"} {
		sentTotal.WithLabelValues(template, "dead")
	}
}

// UserLookup resolves the address a user id refers to. The notification
// service owns no copy of it (Article IX).
type UserLookup interface {
	UserEmail(ctx context.Context, userID string) (string, error)
}

// Worker sends due notifications, retrying with backoff and dead-lettering
// what it cannot deliver.
type Worker struct {
	store    *Store
	provider Provider
	users    UserLookup
	logger   *slog.Logger

	BatchSize   int32
	MaxAttempts int32
	Poll        time.Duration
	Backoff     time.Duration
}

// NewWorker returns a Worker.
func NewWorker(store *Store, provider Provider, users UserLookup, logger *slog.Logger) *Worker {
	return &Worker{
		store: store, provider: provider, users: users, logger: logger,
		BatchSize: 20, MaxAttempts: 5, Poll: time.Second, Backoff: 5 * time.Second,
	}
}

// Run sends until ctx is canceled.
func (w *Worker) Run(ctx context.Context) {
	ticker := time.NewTicker(w.Poll)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if _, err := w.Once(ctx); err != nil && ctx.Err() == nil {
				w.logger.Warn("notification worker", "err", err)
			}
		}
	}
}

// Once sends one batch.
func (w *Worker) Once(ctx context.Context) (int, error) {
	due, err := w.store.Due(ctx, w.BatchSize)
	if err != nil {
		return 0, err
	}
	for _, n := range due {
		w.send(ctx, n)
	}
	return len(due), nil
}

func (w *Worker) send(ctx context.Context, n Notification) {
	log := w.logger.With("notification", n.ID, "template", n.Template)

	var params map[string]string
	if err := json.Unmarshal(n.Payload, &params); err != nil {
		_ = w.store.Dead(ctx, n.ID, "payload is not valid JSON")
		sentTotal.WithLabelValues(n.Template, "dead").Inc()
		return
	}

	email, err := w.users.UserEmail(ctx, n.UserID)
	if err != nil {
		w.fail(ctx, log, n, "lookup recipient: "+err.Error())
		return
	}
	subject, body, err := Render(n.Template, params)
	if err != nil {
		// A template or parameter problem will not fix itself by retrying.
		_ = w.store.Dead(ctx, n.ID, err.Error())
		sentTotal.WithLabelValues(n.Template, "dead").Inc()
		log.ErrorContext(ctx, "template cannot render; dead-lettered", "err", err)
		return
	}

	ref, err := w.provider.Send(ctx, Message{To: email, Subject: subject, Body: body})
	if err != nil {
		w.fail(ctx, log, n, err.Error())
		return
	}
	if err := w.store.Sent(ctx, n.ID, ref); err != nil {
		log.ErrorContext(ctx, "record delivery", "err", err)
		return
	}
	sentTotal.WithLabelValues(n.Template, "sent").Inc()
	log.InfoContext(ctx, "notification sent", "provider", w.provider.Name())
}

func (w *Worker) fail(ctx context.Context, log *slog.Logger, n Notification, cause string) {
	if n.Attempts >= w.MaxAttempts {
		if err := w.store.Dead(ctx, n.ID, cause); err != nil {
			log.ErrorContext(ctx, "record dead letter", "err", err)
		}
		sentTotal.WithLabelValues(n.Template, "dead").Inc()
		log.ErrorContext(ctx, "notification dead-lettered", "attempts", n.Attempts, "err", cause)
		return
	}
	delay := w.backoff(n.Attempts)
	if err := w.store.Retry(ctx, n.ID, cause, delay); err != nil {
		log.ErrorContext(ctx, "schedule retry", "err", err)
	}
	sentTotal.WithLabelValues(n.Template, "retry").Inc()
	log.WarnContext(ctx, "notification failed, retrying", "attempt", n.Attempts, "in", delay, "err", cause)
}

// backoff doubles per attempt with jitter, up to ten minutes.
func (w *Worker) backoff(attempts int32) time.Duration {
	d := w.Backoff << min(attempts, 7)
	if d > 10*time.Minute {
		d = 10 * time.Minute
	}
	return d/2 + rand.N(d/2+1)
}
