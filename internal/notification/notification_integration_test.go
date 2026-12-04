//go:build integration

package notification_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	notificationmigrations "github.com/donaina/echo/db/notification"
	"github.com/donaina/echo/internal/notification"
	"github.com/donaina/echo/internal/platform/events"
	"github.com/donaina/echo/internal/platform/migrate"
	"github.com/donaina/echo/internal/platform/postgres"
	"github.com/donaina/echo/internal/platform/testkit"
)

type lookup map[string]string

func (l lookup) UserEmail(_ context.Context, id string) (string, error) {
	if email, ok := l[id]; ok {
		return email, nil
	}
	return "", errors.New("no such user")
}

type provider struct {
	errs  int // how many sends fail before succeeding
	sends int
	last  notification.Message
}

func (p *provider) Name() string { return "test" }

func (p *provider) Send(_ context.Context, m notification.Message) (string, error) {
	p.sends++
	p.last = m
	if p.sends <= p.errs {
		return "", errors.New("provider is down")
	}
	return "ref-1", nil
}

func setup(t *testing.T) (*notification.Store, *pgxpool.Pool, *slog.Logger) {
	t.Helper()
	ctx := context.Background()
	pool, err := postgres.NewPool(ctx, testkit.Postgres(t), 4)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(pool.Close)
	if err := migrate.Up(ctx, pool, notificationmigrations.Migrations); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return notification.NewStore(pool), pool, slog.New(slog.NewTextHandler(io.Discard, nil))
}

func completedEvent(t *testing.T) events.Envelope {
	t.Helper()
	env, err := events.New(events.Fact{
		Type: "transfer.completed", TenantID: "t_main", CorrelationID: "corr-1",
		CausationID: "01J-transfer", PartitionKey: "acct-1",
		Data: map[string]any{
			"transfer_id": "01J-transfer", "user_id": "01J-user",
			"from_account": "acct-1", "destination": "0123456789",
			"amount_minor": 25000, "currency": "NGN", "reference": "rent",
		},
	})
	if err != nil {
		t.Fatalf("events.New: %v", err)
	}
	return env
}

func TestConsumeIsIdempotent(t *testing.T) {
	store, pool, logger := setup(t)
	handler := notification.NewHandler(store, logger)
	env := completedEvent(t)

	for i := 0; i < 3; i++ {
		if err := handler.Handle(context.Background(), env); err != nil {
			t.Fatalf("Handle %d: %v", i, err)
		}
	}
	var rows int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM notifications`).Scan(&rows); err != nil {
		t.Fatalf("count: %v", err)
	}
	if rows != 1 {
		t.Fatalf("notifications = %d, want 1 for one event", rows)
	}
}

func TestWorkerSendsAndRecords(t *testing.T) {
	store, pool, logger := setup(t)
	handler := notification.NewHandler(store, logger)
	if err := notification.Load(); err != nil {
		t.Fatalf("Load: %v", err)
	}
	if err := handler.Handle(context.Background(), completedEvent(t)); err != nil {
		t.Fatalf("Handle: %v", err)
	}

	p := &provider{}
	worker := notification.NewWorker(store, p, lookup{"01J-user": "alice@example.com"}, logger)
	if n, err := worker.Once(context.Background()); err != nil || n != 1 {
		t.Fatalf("Once = %d, %v", n, err)
	}
	if p.sends != 1 || p.last.To != "alice@example.com" {
		t.Fatalf("provider saw %+v", p.last)
	}
	if p.last.Subject == "" || p.last.Body == "" {
		t.Fatal("message is empty")
	}

	var status string
	if err := pool.QueryRow(context.Background(), `SELECT status FROM notifications`).Scan(&status); err != nil {
		t.Fatalf("read: %v", err)
	}
	if status != "sent" {
		t.Fatalf("status = %q, want sent", status)
	}
}

func TestWorkerRetriesThenDeadLetters(t *testing.T) {
	store, pool, logger := setup(t)
	handler := notification.NewHandler(store, logger)
	if err := notification.Load(); err != nil {
		t.Fatalf("Load: %v", err)
	}
	if err := handler.Handle(context.Background(), completedEvent(t)); err != nil {
		t.Fatalf("Handle: %v", err)
	}

	p := &provider{errs: 100}
	worker := notification.NewWorker(store, p, lookup{"01J-user": "alice@example.com"}, logger)
	worker.MaxAttempts = 1
	worker.Backoff = time.Millisecond

	for i := 0; i < 3; i++ {
		_, _ = worker.Once(context.Background())
		time.Sleep(5 * time.Millisecond)
	}
	var status string
	var attempts int
	if err := pool.QueryRow(context.Background(),
		`SELECT status, attempts FROM notifications`).Scan(&status, &attempts); err != nil {
		t.Fatalf("read: %v", err)
	}
	if status != "dead" {
		t.Fatalf("status = %q after repeated failure, want dead", status)
	}
	if attempts < 1 {
		t.Fatalf("attempts = %d", attempts)
	}
}

func TestWorkerWaitsWhenTheRecipientCannotBeResolved(t *testing.T) {
	store, pool, logger := setup(t)
	handler := notification.NewHandler(store, logger)
	if err := notification.Load(); err != nil {
		t.Fatalf("Load: %v", err)
	}
	if err := handler.Handle(context.Background(), completedEvent(t)); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	p := &provider{}
	worker := notification.NewWorker(store, p, lookup{}, logger)
	worker.Backoff = time.Millisecond
	if _, err := worker.Once(context.Background()); err != nil {
		t.Fatalf("Once: %v", err)
	}
	if p.sends != 0 {
		t.Fatal("sent a message for a user that does not resolve")
	}
	var status string
	if err := pool.QueryRow(context.Background(), `SELECT status FROM notifications`).Scan(&status); err != nil {
		t.Fatalf("read: %v", err)
	}
	if status != "pending" {
		t.Fatalf("status = %q, want pending (retry scheduled)", status)
	}
}

func TestTemplatesRefuseMissingParameters(t *testing.T) {
	if err := notification.Load(); err != nil {
		t.Fatalf("Load: %v", err)
	}
	if _, _, err := notification.Render("transfer_receipt", map[string]string{"Amount": "NGN 1.00"}); err == nil {
		t.Fatal("rendered a receipt with missing parameters")
	}
	subject, body, err := notification.Render("transfer_receipt", notification.MoneyParams(25000, "NGN", "rent", "0123456789", "01J"))
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	if subject == "" || body == "" {
		t.Fatal("empty message")
	}
}
