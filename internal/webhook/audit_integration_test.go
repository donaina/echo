//go:build integration

package webhook_test

import (
	"context"
	"testing"
	"time"

	"github.com/donaina/echo/internal/webhook"
)

// TestOperatorActionWithoutItsAuditDoesNotHappen: a replay or a disable and
// its audit row commit together.
func TestOperatorActionWithoutItsAuditDoesNotHappen(t *testing.T) {
	store, svc, cipher, pool, logger := setup(t)
	ctx := context.Background()
	exec := func(sql string) {
		if _, err := pool.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	rec := &receiver{}
	srv := rec.server(t)
	res, err := svc.Subscribe(ctx, webhook.SubscribeInput{
		URL: srv.URL, EventTypes: []string{"transfer.completed"},
	}, "partner-1")
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	if err := webhook.NewConsumerHandler(store, logger).Handle(ctx, event(t)); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	worker := webhook.NewWorker(store, cipher, webhook.NewGuard([]string{"127.0.0.1"}).Client(5*time.Second), logger)
	if _, err := worker.Once(ctx); err != nil {
		t.Fatalf("Once: %v", err)
	}
	delivered := func() int {
		rec.mu.Lock()
		defer rec.mu.Unlock()
		return len(rec.bodies)
	}
	if delivered() != 1 {
		t.Fatalf("delivered %d, want 1", delivered())
	}

	exec(`ALTER TABLE audit_log ADD CONSTRAINT refuse_audit CHECK (false) NOT VALID`)
	if _, err := svc.Replay(ctx, res.Subscription.ID, "operator-1",
		time.Now().Add(-time.Hour), time.Now().Add(time.Hour), "partner missed it"); err == nil {
		t.Error("a replay ran without its audit row")
	}
	if _, err := worker.Once(ctx); err != nil {
		t.Fatalf("Once: %v", err)
	}
	if delivered() != 1 {
		t.Errorf("delivered %d after a failed replay, want 1: nothing requeued", delivered())
	}
	if err := svc.Disable(ctx, res.Subscription.ID, "operator-1", "partner asked"); err == nil {
		t.Error("a subscription was disabled without its audit row")
	}
	sub, err := store.Subscription(ctx, res.Subscription.ID)
	if err != nil {
		t.Fatal(err)
	}
	if sub.Status != "active" {
		t.Errorf("status = %s after a failed disable, want active", sub.Status)
	}
}
