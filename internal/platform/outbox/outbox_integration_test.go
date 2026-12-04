//go:build integration

package outbox_test

import (
	"context"
	"io"
	"log/slog"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/oklog/ulid/v2"

	transfermigrations "github.com/donaina/echo/db/transfer"
	"github.com/donaina/echo/internal/platform/events"
	"github.com/donaina/echo/internal/platform/migrate"
	"github.com/donaina/echo/internal/platform/natsx"
	"github.com/donaina/echo/internal/platform/outbox"
	"github.com/donaina/echo/internal/platform/postgres"
	"github.com/donaina/echo/internal/platform/testkit"
)

func setup(t *testing.T) (*pgxpool.Pool, jetstream.JetStream) {
	t.Helper()
	ctx := context.Background()
	pool, err := postgres.NewPool(ctx, testkit.Postgres(t), 4)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(pool.Close)
	if err := migrate.Up(ctx, pool, transfermigrations.Migrations); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	nc, js, err := natsx.Connect(ctx, testkit.NATS(t), "outbox-test")
	if err != nil {
		t.Fatalf("nats: %v", err)
	}
	t.Cleanup(nc.Close)
	return pool, js
}

func insertEvent(t *testing.T, pool *pgxpool.Pool, typ string) string {
	t.Helper()
	env, err := events.New(events.Fact{
		Type: typ, TenantID: "t_main", CorrelationID: "corr-1",
		CausationID: "01J-x", PartitionKey: "acct-1",
		Data: map[string]any{"amount_minor": 250, "currency": "NGN"},
	})
	if err != nil {
		t.Fatalf("events.New: %v", err)
	}
	payload, headers, err := env.Marshal()
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if _, err := pool.Exec(context.Background(), `
		INSERT INTO outbox (id, tenant_id, aggregate_type, aggregate_id, event_type, payload, headers)
		VALUES ($1, 't_main', 'transfer', 'agg-1', $2, $3, $4)`,
		ulid.Make().String(), typ, payload, headers); err != nil {
		t.Fatalf("insert: %v", err)
	}
	return env.EventID
}

// TestRelayPublishesOnceAndIsIdempotent is the Article VI proof: the event
// leaves, it is marked published, and republishing the same row does not
// produce a second message.
func TestRelayPublishesOnceAndIsIdempotent(t *testing.T) {
	pool, js := setup(t)
	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	relay := outbox.NewRelay(pool, js, logger, "test")

	eventID := insertEvent(t, pool, "transfer.completed")

	n, err := relay.PublishBatch(ctx)
	if err != nil || n != 1 {
		t.Fatalf("PublishBatch = %d, %v", n, err)
	}

	var published bool
	if err := pool.QueryRow(ctx,
		`SELECT published_at IS NOT NULL FROM outbox`).Scan(&published); err != nil {
		t.Fatalf("read: %v", err)
	}
	if !published {
		t.Fatal("the event was not marked published")
	}

	stream, err := js.Stream(ctx, "PAYMENTS_TRANSFER")
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	msg, err := stream.GetLastMsgForSubject(ctx, "payments.transfer.completed")
	if err != nil {
		t.Fatalf("no published message: %v", err)
	}
	env, err := events.Parse(msg.Data)
	if err != nil {
		t.Fatalf("published payload: %v", err)
	}
	if env.EventID != eventID {
		t.Fatalf("published event id = %q, want %q", env.EventID, eventID)
	}

	// Simulate a crash between publish and mark: the row is unpublished
	// again, and the relay republishes it. The stream's duplicate window
	// drops the second copy because the message id is the event id.
	if _, err := pool.Exec(ctx, `UPDATE outbox SET published_at = NULL`); err != nil {
		t.Fatalf("reset: %v", err)
	}
	if n, err := relay.PublishBatch(ctx); err != nil || n != 1 {
		t.Fatalf("second PublishBatch = %d, %v", n, err)
	}
	info, err := stream.Info(ctx)
	if err != nil {
		t.Fatalf("stream info: %v", err)
	}
	if info.State.Msgs != 1 {
		t.Fatalf("stream holds %d messages, want 1: the duplicate was not dropped", info.State.Msgs)
	}
}
