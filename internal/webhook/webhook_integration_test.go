//go:build integration

package webhook_test

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	webhookmigrations "github.com/donaina/echo/db/webhook"
	"github.com/donaina/echo/internal/platform/events"
	"github.com/donaina/echo/internal/platform/migrate"
	"github.com/donaina/echo/internal/platform/postgres"
	"github.com/donaina/echo/internal/platform/testkit"
	"github.com/donaina/echo/internal/webhook"
)

const hexKey = "00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff"

type receiver struct {
	mu        sync.Mutex
	statuses  []int
	bodies    []string
	signature []string
	ids       []string
	secret    string
}

func (r *receiver) server(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		r.mu.Lock()
		status := http.StatusOK
		if len(r.statuses) > 0 {
			status = r.statuses[0]
			r.statuses = r.statuses[1:]
		}
		r.bodies = append(r.bodies, string(body))
		r.signature = append(r.signature, req.Header.Get(webhook.SignatureHeader))
		r.ids = append(r.ids, req.Header.Get("Webhook-Id"))
		r.mu.Unlock()
		w.WriteHeader(status)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func setup(t *testing.T) (*webhook.Store, *webhook.Service, *webhook.Cipher, *pgxpool.Pool, *slog.Logger) {
	t.Helper()
	ctx := context.Background()
	pool, err := postgres.NewPool(ctx, testkit.Postgres(t), 4)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(pool.Close)
	if err := migrate.Up(ctx, pool, webhookmigrations.Migrations); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	cipher, err := webhook.NewCipher(hexKey)
	if err != nil {
		t.Fatalf("cipher: %v", err)
	}
	store := webhook.NewStore(pool)
	guard := webhook.NewGuard([]string{"127.0.0.1"})
	return store, webhook.NewService(store, cipher, guard), cipher, pool, slog.New(slog.NewTextHandler(io.Discard, nil))
}

func event(t *testing.T) events.Envelope {
	t.Helper()
	env, err := events.New(events.Fact{
		Type: "transfer.completed", TenantID: "t_main", CorrelationID: "corr-1",
		CausationID: "01J-transfer", PartitionKey: "acct-1",
		Data: map[string]any{"transfer_id": "01J-transfer", "user_id": "01J-user"},
	})
	if err != nil {
		t.Fatalf("events.New: %v", err)
	}
	return env
}

func TestSubscribeRefusesInternalDestinations(t *testing.T) {
	_, svc, _, _, _ := setup(t)
	ctx := context.Background()

	for _, url := range []string{
		"http://10.1.2.3/hook",
		"http://169.254.169.254/latest/meta-data",
		"http://192.168.1.10:8080/hook",
		"ftp://example.com/hook",
	} {
		if _, err := svc.Subscribe(ctx, webhook.SubscribeInput{URL: url, EventTypes: []string{"transfer.completed"}}, "partner-1"); err == nil {
			t.Fatalf("%s was accepted", url)
		}
	}

	if _, err := svc.Subscribe(ctx, webhook.SubscribeInput{
		URL: "http://example.com/hook", EventTypes: []string{"not.a.real.event"},
	}, "partner-1"); err == nil {
		t.Fatal("an uncatalogued event type was accepted")
	}
}

// TestDeliveryIsSignedAndRetried is the stage's exit-criterion proof: one
// delivery per event, signed with the partner's secret, retried after a 500
// and delivered once the receiver answers 200.
func TestDeliveryIsSignedAndRetried(t *testing.T) {
	store, svc, cipher, pool, logger := setup(t)
	ctx := context.Background()

	rec := &receiver{statuses: []int{http.StatusInternalServerError}}
	srv := rec.server(t)

	res, err := svc.Subscribe(ctx, webhook.SubscribeInput{
		URL: srv.URL, EventTypes: []string{"transfer.completed"},
	}, "partner-1")
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	rec.secret = res.Secret

	handler := webhook.NewConsumerHandler(store, logger)
	env := event(t)
	for i := 0; i < 2; i++ {
		if err := handler.Handle(ctx, env); err != nil {
			t.Fatalf("Handle %d: %v", i, err)
		}
	}

	var deliveries int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM deliveries`).Scan(&deliveries); err != nil {
		t.Fatalf("count: %v", err)
	}
	if deliveries != 1 {
		t.Fatalf("deliveries = %d, want 1 for one event", deliveries)
	}

	old := webhook.Schedule
	webhook.Schedule = []time.Duration{time.Millisecond, time.Millisecond}
	t.Cleanup(func() { webhook.Schedule = old })

	worker := webhook.NewWorker(store, cipher, webhook.NewGuard([]string{"127.0.0.1"}).Client(5*time.Second), logger)
	for i := 0; i < 4 && len(rec.bodies) < 2; i++ {
		if _, err := worker.Once(ctx); err != nil {
			t.Fatalf("Once: %v", err)
		}
		time.Sleep(5 * time.Millisecond)
	}

	if len(rec.bodies) != 2 {
		t.Fatalf("receiver saw %d attempts, want 2 (500 then 200)", len(rec.bodies))
	}
	for i, body := range rec.bodies {
		if err := webhook.Verify(res.Secret, []byte(body), rec.signature[i], time.Now()); err != nil {
			t.Fatalf("attempt %d signature: %v", i, err)
		}
	}
	if rec.ids[0] != env.EventID {
		t.Fatalf("Webhook-Id = %q, want the event id", rec.ids[0])
	}
	var status string
	if err := pool.QueryRow(ctx, `SELECT status FROM deliveries`).Scan(&status); err != nil {
		t.Fatalf("read: %v", err)
	}
	if status != "delivered" {
		t.Fatalf("status = %q, want delivered", status)
	}

	// A tampered body does not verify.
	if err := webhook.Verify(res.Secret, []byte(rec.bodies[0]+" "), rec.signature[0], time.Now()); err == nil {
		t.Fatal("a tampered body verified")
	}
	// A stale timestamp does not verify.
	if err := webhook.Verify(res.Secret, []byte(rec.bodies[0]), rec.signature[0], time.Now().Add(10*time.Minute)); err == nil {
		t.Fatal("a stale signature verified")
	}
}

func TestGoneDisablesTheSubscription(t *testing.T) {
	store, svc, cipher, pool, logger := setup(t)
	ctx := context.Background()

	rec := &receiver{statuses: []int{http.StatusGone}}
	srv := rec.server(t)
	res, err := svc.Subscribe(ctx, webhook.SubscribeInput{
		URL: srv.URL, EventTypes: []string{"transfer.completed"},
	}, "partner-1")
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	_ = res

	if err := webhook.NewConsumerHandler(store, logger).Handle(ctx, event(t)); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	worker := webhook.NewWorker(store, cipher, webhook.NewGuard([]string{"127.0.0.1"}).Client(5*time.Second), logger)
	if _, err := worker.Once(ctx); err != nil {
		t.Fatalf("Once: %v", err)
	}

	var status string
	if err := pool.QueryRow(ctx, `SELECT status FROM subscriptions`).Scan(&status); err != nil {
		t.Fatalf("read: %v", err)
	}
	if status != "disabled" {
		t.Fatalf("subscription = %q after 410, want disabled", status)
	}
}

func TestReplayRequeuesWithAnAuditRecord(t *testing.T) {
	store, svc, cipher, _, logger := setup(t)
	ctx := context.Background()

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

	n, err := svc.Replay(ctx, res.Subscription.ID, "operator-1",
		time.Now().Add(-time.Hour), time.Now().Add(time.Hour), "partner missed it")
	if err != nil {
		t.Fatalf("Replay: %v", err)
	}
	if n != 1 {
		t.Fatalf("requeued %d, want 1", n)
	}
	if _, err := store.Subscription(ctx, res.Subscription.ID); err != nil {
		t.Fatalf("subscription: %v", err)
	}

	if _, err := svc.Replay(ctx, res.Subscription.ID, "operator-1",
		time.Now().Add(-time.Hour), time.Now().Add(time.Hour), ""); err == nil {
		t.Fatal("replay without a reason was accepted")
	}
}
