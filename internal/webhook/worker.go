package webhook

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/oklog/ulid/v2"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

var (
	attemptsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "echo_webhook_attempts_total",
		Help: "Webhook delivery attempts, by what happened next.",
	}, []string{"outcome"})
)

// It starts at zero, so that an alert sees the first dead delivery increase it.
func init() { attemptsTotal.WithLabelValues("dead") }

// Schedule is how long the sender waits before each retry: a day and a bit in
// all, so a receiver that is down overnight still gets everything.
var Schedule = []time.Duration{
	10 * time.Second, 30 * time.Second, 2 * time.Minute, 10 * time.Minute,
	time.Hour, 6 * time.Hour, 24 * time.Hour,
}

// AutoPauseAfter is how many dead deliveries in a day pause a subscription.
const AutoPauseAfter = 10

// Worker sends due deliveries.
type Worker struct {
	store  *Store
	cipher *Cipher
	client *http.Client
	logger *slog.Logger

	BatchSize int32
	Poll      time.Duration
}

// NewWorker returns a Worker that sends through client.
func NewWorker(store *Store, cipher *Cipher, client *http.Client, logger *slog.Logger) *Worker {
	return &Worker{store: store, cipher: cipher, client: client, logger: logger,
		BatchSize: 20, Poll: time.Second}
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
				w.logger.Warn("webhook worker", "err", err)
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
	for _, d := range due {
		w.deliver(ctx, d)
	}
	return len(due), nil
}

func (w *Worker) deliver(ctx context.Context, d Delivery) {
	log := w.logger.With("delivery", d.ID, "event", d.EventID, "subscription", d.SubscriptionID)

	sub, err := w.store.Subscription(ctx, d.SubscriptionID)
	if err != nil {
		_ = w.store.Dead(ctx, d.ID, 0, "subscription is gone")
		attemptsTotal.WithLabelValues("dead").Inc()
		return
	}
	if sub.Status != "active" {
		_ = w.store.Dead(ctx, d.ID, 0, "subscription is "+sub.Status)
		attemptsTotal.WithLabelValues("dead").Inc()
		return
	}
	secret, err := w.cipher.Decrypt(sub.SecretCiphertext)
	if err != nil {
		_ = w.store.Dead(ctx, d.ID, 0, "secret cannot be opened")
		attemptsTotal.WithLabelValues("dead").Inc()
		log.ErrorContext(ctx, "secret cannot be opened", "err", err)
		return
	}

	status, err := w.post(ctx, sub.URL, secret, d)
	if err != nil {
		w.retry(ctx, log, d, 0, err.Error())
		return
	}
	switch {
	case status >= 200 && status < 300:
		if err := w.store.Delivered(ctx, d.ID, status); err != nil {
			log.ErrorContext(ctx, "record delivery", "err", err)
		}
		attemptsTotal.WithLabelValues("delivered").Inc()
		log.InfoContext(ctx, "webhook delivered", "status", status)
	case status == http.StatusGone:
		// The partner said the endpoint is gone: stop sending to it.
		_ = w.store.Delivered(ctx, d.ID, status)
		_ = w.store.SetStatus(ctx, sub.ID, "disabled")
		attemptsTotal.WithLabelValues("gone").Inc()
		log.WarnContext(ctx, "endpoint gone; subscription disabled")
	default:
		w.retry(ctx, log, d, status, fmt.Sprintf("receiver answered %d", status))
	}
}

func (w *Worker) post(ctx context.Context, url, secret string, d Delivery) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(d.Payload))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Webhook-Id", d.EventID)
	req.Header.Set("Webhook-Signature", Sign(secret, d.Payload, time.Now().UTC()))
	req.Header.Set("User-Agent", "echo-webhook/1")

	resp, err := w.client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	return resp.StatusCode, nil
}

// retry schedules the next attempt, or dead-letters after the schedule runs
// out. Enough dead deliveries pause the subscription instead of hammering it.
func (w *Worker) retry(ctx context.Context, log *slog.Logger, d Delivery, status int, cause string) {
	attempt := int(d.Attempts)
	if attempt > len(Schedule) {
		if err := w.store.Dead(ctx, d.ID, status, cause); err != nil {
			log.ErrorContext(ctx, "record dead delivery", "err", err)
		}
		attemptsTotal.WithLabelValues("dead").Inc()
		log.ErrorContext(ctx, "delivery dead-lettered", "attempts", d.Attempts, "err", cause)
		if dead, err := w.store.DeadIn24h(ctx, d.SubscriptionID); err == nil && dead >= AutoPauseAfter {
			_ = w.store.SetStatus(ctx, d.SubscriptionID, "paused")
			log.WarnContext(ctx, "subscription paused after repeated failure", "dead_in_24h", dead)
		}
		return
	}
	delay := Schedule[attempt-1]
	if err := w.store.Retry(ctx, d.ID, status, cause, delay); err != nil {
		log.ErrorContext(ctx, "schedule retry", "err", err)
	}
	attemptsTotal.WithLabelValues("retry").Inc()
	log.WarnContext(ctx, "delivery failed, retrying", "attempt", d.Attempts, "in", delay, "err", cause)
}

func newID() string { return ulid.Make().String() }
