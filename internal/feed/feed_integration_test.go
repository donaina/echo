//go:build integration

package feed_test

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	feedmigrations "github.com/donaina/echo/db/feed"
	"github.com/donaina/echo/internal/feed"
	"github.com/donaina/echo/internal/platform/events"
	"github.com/donaina/echo/internal/platform/migrate"
	"github.com/donaina/echo/internal/platform/postgres"
	"github.com/donaina/echo/internal/platform/testkit"
)

func setup(t *testing.T) (*feed.Store, *pgxpool.Pool) {
	t.Helper()
	ctx := context.Background()
	pool, err := postgres.NewPool(ctx, testkit.Postgres(t), 4)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(pool.Close)
	if err := migrate.Up(ctx, pool, feedmigrations.Migrations); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return feed.NewStore(pool), pool
}

func event(t *testing.T, typ, account string, amount int64) events.Envelope {
	t.Helper()
	env, err := events.New(events.Fact{
		Type: typ, TenantID: "t_main", CorrelationID: "corr-1",
		CausationID: "01J-cause", PartitionKey: account,
		Data: map[string]any{
			"account_id": account, "amount_minor": amount, "currency": "NGN",
		},
	})
	if err != nil {
		t.Fatalf("events.New: %v", err)
	}
	return env
}

func TestProjectionIsIdempotent(t *testing.T) {
	store, pool := setup(t)
	ctx := context.Background()
	env := event(t, "wallet.credited", "acct-1", 500)

	for i := 0; i < 3; i++ {
		if _, err := store.Consume(ctx, feed.TransferConsumer, env); err != nil {
			t.Fatalf("Consume %d: %v", i, err)
		}
	}
	var rows int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM proj_events`).Scan(&rows); err != nil {
		t.Fatalf("count: %v", err)
	}
	if rows != 1 {
		t.Fatalf("projected %d events for one event", rows)
	}
}

func TestFeedPagesAndFilters(t *testing.T) {
	store, _ := setup(t)
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		if _, err := store.Consume(ctx, feed.TransferConsumer, event(t, "wallet.credited", "acct-1", int64(i+1))); err != nil {
			t.Fatalf("Consume: %v", err)
		}
	}
	if _, err := store.Consume(ctx, feed.TransferConsumer, event(t, "transfer.completed", "acct-1", 9)); err != nil {
		t.Fatalf("Consume: %v", err)
	}

	page, err := store.Events(ctx, "", nil, 2)
	if err != nil {
		t.Fatalf("Events: %v", err)
	}
	if len(page.Items) != 2 || page.NextCursor == "" {
		t.Fatalf("page = %d items, cursor %q", len(page.Items), page.NextCursor)
	}
	rest, err := store.Events(ctx, page.NextCursor, nil, 10)
	if err != nil {
		t.Fatalf("Events: %v", err)
	}
	if len(rest.Items) != 2 {
		t.Fatalf("second page = %d items, want 2", len(rest.Items))
	}

	filtered, err := store.Events(ctx, "", []string{"transfer.completed"}, 10)
	if err != nil {
		t.Fatalf("Events: %v", err)
	}
	if len(filtered.Items) != 1 || filtered.Items[0].Type != "transfer.completed" {
		t.Fatalf("filtered = %+v", filtered.Items)
	}
	if filtered.AsOf.IsZero() {
		t.Fatal("the feed has no watermark")
	}

	account, err := store.AccountEvents(ctx, "acct-1", 10)
	if err != nil {
		t.Fatalf("AccountEvents: %v", err)
	}
	if len(account) != 4 {
		t.Fatalf("account events = %d, want 4", len(account))
	}
}

func TestCursorIsRefusedWhenItIsNotOurs(t *testing.T) {
	store, _ := setup(t)
	if _, err := store.Events(context.Background(), "not-a-cursor", nil, 10); err == nil {
		t.Fatal("an invalid cursor was accepted")
	}
}
