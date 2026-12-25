//go:build integration

package transfer_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/donaina/echo/internal/transfer"
	"github.com/donaina/echo/internal/transfer/rail"
)

const railToken = "rail-test-token"

func discard() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// railServer mounts the rail-facing API over the fixture's store and wallet.
func railServer(t *testing.T, f *fixture) *httptest.Server {
	t.Helper()
	api := transfer.NewRailAPI(f.store, f.wallet, railToken, discard())
	mux := http.NewServeMux()
	mux.Handle("POST /rail/inbound", api.RequireToken(http.HandlerFunc(api.Inbound)))
	mux.Handle("POST /settlement/cycles", http.HandlerFunc(api.Settle))
	mux.Handle("GET /settlement/cycles", http.HandlerFunc(api.Cycles))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// openSession creates the rail session an inbound test delivers into.
func openSession(t *testing.T, f *fixture, id string) {
	t.Helper()
	day, err := time.Parse("2006-01-02", time.Now().UTC().Format("2006-01-02"))
	if err != nil {
		t.Fatalf("day: %v", err)
	}
	if _, err := f.store.EnsureSession(context.Background(), id, day, day, day.Add(24*time.Hour)); err != nil {
		t.Fatalf("session: %v", err)
	}
}

func inbound(t *testing.T, srv *httptest.Server, session, instruction, account string, amount int64) (int, map[string]string) {
	t.Helper()
	body, _ := json.Marshal(map[string]any{
		"session_id": session, "instruction_id": instruction, "account_id": account,
		"amount_minor": amount, "currency": "NGN", "sender_account": "999",
		"reference": "from-" + instruction,
	})
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/rail/inbound", strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", railToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("inbound: %v", err)
	}
	defer resp.Body.Close()
	out := map[string]string{}
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

// TestInboundDuplicateDeliveryCreditsOnce is the rail's central rule: the
// switch may deliver the same instruction twice, and the customer is credited
// once.
func TestInboundDuplicateDeliveryCreditsOnce(t *testing.T) {
	f := newFixture(t)
	openSession(t, f, "nip-s1")
	srv := railServer(t, f)

	status, first := inbound(t, srv, "nip-s1", "instr-1", "alice", 2_500)
	if status != http.StatusOK || first["status"] != "applied" {
		t.Fatalf("first delivery = %d %v", status, first)
	}
	status, second := inbound(t, srv, "nip-s1", "instr-1", "alice", 2_500)
	if status != http.StatusOK || second["status"] != "applied" {
		t.Fatalf("duplicate delivery = %d %v", status, second)
	}
	if got := f.wallet.balanceOf("alice"); got != 2_500 {
		t.Fatalf("alice balance = %d after two deliveries, want 2500", got)
	}
	if got := f.wallet.railCreditCount(); got != 1 {
		t.Fatalf("wallet credits = %d, want 1", got)
	}

	var events int
	if err := f.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM outbox WHERE event_type = 'wallet.credited'`).Scan(&events); err != nil {
		t.Fatalf("outbox: %v", err)
	}
	if events != 1 {
		t.Fatalf("wallet.credited events = %d, want 1", events)
	}
}

// TestInboundToAFrozenAccountGoesToSuspense: money is never dropped, and it is
// visible.
func TestInboundToAFrozenAccountGoesToSuspense(t *testing.T) {
	f := newFixture(t)
	openSession(t, f, "nip-s1")
	f.wallet.freeze("frozen-wallet")
	srv := railServer(t, f)

	status, out := inbound(t, srv, "nip-s1", "instr-2", "frozen-wallet", 1_000)
	if status != http.StatusOK || out["status"] != "suspense" {
		t.Fatalf("frozen destination = %d %v", status, out)
	}
	if got := f.wallet.balanceOf("suspense-account"); got != 1_000 {
		t.Fatalf("suspense = %d, want 1000", got)
	}
}

// TestSuspenseCreditIsSettled: money the switch delivered is in its
// settlement total whether it reached the customer or suspense, so the cycle
// matches the switch's own figure.
func TestSuspenseCreditIsSettled(t *testing.T) {
	f := newFixture(t)
	openSession(t, f, "nip-s1")
	f.wallet.freeze("frozen-wallet")
	srv := railServer(t, f)

	if status, out := inbound(t, srv, "nip-s1", "in-1", "alice", 3_000); status != 200 || out["status"] != "applied" {
		t.Fatalf("inbound to alice = %d %v", status, out)
	}
	if status, out := inbound(t, srv, "nip-s1", "in-2", "frozen-wallet", 1_000); status != 200 || out["status"] != "suspense" {
		t.Fatalf("inbound to a frozen wallet = %d %v", status, out)
	}

	day, _ := time.Parse("2006-01-02", time.Now().UTC().Format("2006-01-02"))
	cycle, err := f.store.SettleCycle(context.Background(), day, "NGN")
	if err != nil {
		t.Fatalf("SettleCycle: %v", err)
	}
	if cycle.InboundMinor != 4_000 || cycle.NetPositionMinor != 4_000 {
		t.Fatalf("inbound = %d, net = %d; want 4000 and 4000", cycle.InboundMinor, cycle.NetPositionMinor)
	}
}

// TestOutboundUnknownResolvesByStatusQuery is Article VII at the rail: a hang
// parks the saga, and only the switch's own answer moves it.
func TestOutboundUnknownResolvesByEnquiry(t *testing.T) {
	f := newFixture(t)
	f.wallet.fund("alice", 10_000)
	cal := transfer.NewCalendar(f.store, 0, 24, nil)
	sim := rail.NewSimulator()
	orch := transfer.NewOrchestrator(f.store, f.wallet,
		transfer.NewRailDestination(sim, cal, f.store, "000", discard()), discard())
	orch.Backoff = time.Millisecond
	orch.Lease = time.Second

	saga := f.create(t, "alice", 2_000)
	sim.Script(saga.ID, rail.Unknown)

	ctx := context.Background()
	var done transfer.Saga
	for i := 0; i < 60; i++ {
		if _, err := orch.RunOnce(ctx); err != nil {
			t.Fatalf("RunOnce: %v", err)
		}
		got, err := f.store.Get(ctx, saga.ID)
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		if got.State == transfer.StateCompleted || got.State == transfer.StateFailed {
			done = got
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	// The simulator's enquiry reports what it actually applied: nothing, so
	// the saga parks rather than guessing. Then the switch says it applied.
	if done.State != "" && done.State != transfer.StateResolving {
		t.Fatalf("state = %s before the switch answered", done.State)
	}
	sim.Script(saga.ID, rail.Applied)
	sim.OnQuery(saga.ID, rail.Applied)
	for i := 0; i < 60 && done.State == ""; i++ {
		if _, err := orch.RunOnce(ctx); err != nil {
			t.Fatalf("RunOnce: %v", err)
		}
		got, _ := f.store.Get(ctx, saga.ID)
		if got.State == transfer.StateCompleted || got.State == transfer.StateFailed {
			done = got
		}
		time.Sleep(2 * time.Millisecond)
	}
	if done.State != transfer.StateCompleted {
		t.Fatalf("state = %q after the switch applied it", done.State)
	}
	if got := f.wallet.balanceOf("alice"); got != 8_000 {
		t.Fatalf("alice = %d, want one debit of 2000", got)
	}
}

// TestCutoffRefusesToSend: outside the session an instruction is not sent and
// the source is refunded.
func TestCutoffRefusesToSend(t *testing.T) {
	f := newFixture(t)
	f.wallet.fund("alice", 5_000)
	// A session that opens next hour and never closes before it: closed now.
	cal := transfer.NewCalendar(f.store, time.Now().UTC().Hour()+1, 24, nil)
	sim := rail.NewSimulator()
	orch := transfer.NewOrchestrator(f.store, f.wallet,
		transfer.NewRailDestination(sim, cal, f.store, "000", discard()), discard())
	orch.Backoff = time.Millisecond
	orch.Lease = time.Second

	saga := f.create(t, "alice", 1_000)
	ctx := context.Background()
	for i := 0; i < 60; i++ {
		if _, err := orch.RunOnce(ctx); err != nil {
			t.Fatalf("RunOnce: %v", err)
		}
		got, _ := f.store.Get(ctx, saga.ID)
		if got.State == transfer.StateCompleted || got.State == transfer.StateFailed {
			if got.State != transfer.StateFailed {
				t.Fatalf("state = %s, want failed", got.State)
			}
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	if sim.Applied(saga.ID) {
		t.Fatal("an instruction was sent outside the session")
	}
	if got := f.wallet.balanceOf("alice"); got != 5_000 {
		t.Fatalf("alice = %d, want the hold released", got)
	}
}

// TestSettlementCycleNetIsTheAppliedMovement: the day's position is what the
// switch said it did, inbound minus outbound.
func TestSettlementCycleNet(t *testing.T) {
	f := newFixture(t)
	openSession(t, f, "nip-s1")
	srv := railServer(t, f)
	if status, out := inbound(t, srv, "nip-s1", "in-1", "alice", 3_000); status != 200 || out["status"] != "applied" {
		t.Fatalf("inbound 1 = %d %v", status, out)
	}
	if status, out := inbound(t, srv, "nip-s1", "in-2", "bob", 1_000); status != 200 || out["status"] != "applied" {
		t.Fatalf("inbound 2 = %d %v", status, out)
	}

	// An outbound instruction that applied.
	session, _ := time.Parse("2006-01-02", time.Now().UTC().Format("2006-01-02"))
	sid := "nip-" + session.Format("20060102")
	if _, err := f.store.EnsureSession(context.Background(), sid, session,
		session, session.Add(24*time.Hour)); err != nil {
		t.Fatalf("session: %v", err)
	}
	_, _, err := f.store.RecordInstruction(context.Background(), transfer.RailInstruction{
		ID: ulid.Make().String(), SessionID: sid, Direction: "outbound",
		InstructionID: "out-1", ReferenceNumber: "out-1", AccountID: "alice",
		DestinationAccount: "0123456789", AmountMinor: 500, Currency: "NGN", Status: "applied",
	})
	if err != nil {
		t.Fatalf("record outbound: %v", err)
	}

	cycle, err := f.store.SettleCycle(context.Background(), session, "NGN")
	if err != nil {
		t.Fatalf("SettleCycle: %v", err)
	}
	if cycle.InboundMinor != 4_000 || cycle.OutboundMinor != 500 {
		t.Fatalf("cycle = %+v", cycle)
	}
	if cycle.NetPositionMinor != 3_500 {
		t.Fatalf("net = %d, want 3500", cycle.NetPositionMinor)
	}
}

// TestInboundIsBookedOnItsSessionsDay: a payment from yesterday's session that
// is delivered after midnight settles yesterday, so that is its value date.
func TestInboundIsBookedOnItsSessionsDay(t *testing.T) {
	f := newFixture(t)
	yesterday := time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -1)
	if _, err := f.store.EnsureSession(context.Background(), "nip-late", yesterday, yesterday, yesterday.AddDate(0, 0, 1)); err != nil {
		t.Fatal(err)
	}
	if status, out := inbound(t, railServer(t, f), "nip-late", "in-late", "alice", 500); status != http.StatusOK {
		t.Fatalf("inbound = %d %v", status, out)
	}
	if !f.wallet.creditedOn.Equal(yesterday) {
		t.Fatalf("credited on %s, want %s", f.wallet.creditedOn, yesterday)
	}
}

// TestADayThatChangesIsClosedAgain: money that lands on a day after its cycle
// closed, in either direction, changes the cycle and its closing time. Nothing
// else does.
func TestADayThatChangesIsClosedAgain(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	today := time.Now().UTC().Truncate(24 * time.Hour)
	yesterday := today.AddDate(0, 0, -1)
	for id, day := range map[string]time.Time{"nip-y": yesterday, "nip-t": today} {
		if _, err := f.store.EnsureSession(ctx, id, day, day, day.AddDate(0, 0, 1)); err != nil {
			t.Fatal(err)
		}
	}
	record := func(id, session, direction, status string, amount int64) {
		t.Helper()
		if _, _, err := f.store.RecordInstruction(ctx, transfer.RailInstruction{
			ID: id, SessionID: session, Direction: direction, InstructionID: id,
			AmountMinor: amount, Currency: "NGN", Status: status,
		}); err != nil {
			t.Fatal(err)
		}
	}
	record("out", "nip-y", "outbound", "unknown", 300)
	for _, day := range []time.Time{yesterday, today} {
		if _, err := f.store.SettleCycle(ctx, day, "NGN"); err != nil {
			t.Fatal(err)
		}
	}
	recheck := func(step string, days int, net int64) transfer.SettlementCycle {
		t.Helper()
		before, err := f.store.Cycle(ctx, yesterday, "NGN")
		if err != nil {
			t.Fatal(err)
		}
		changed, err := f.store.RecheckCycles(ctx)
		if err != nil {
			t.Fatal(err)
		}
		after, err := f.store.Cycle(ctx, yesterday, "NGN")
		if err != nil {
			t.Fatal(err)
		}
		if len(changed) != days || after.NetPositionMinor != net || after.ClosedAt.After(before.ClosedAt) != (days > 0) {
			t.Fatalf("%s: %d days changed, net %d, closed %s then %s; want %d days, net %d",
				step, len(changed), after.NetPositionMinor, before.ClosedAt, after.ClosedAt, days, net)
		}
		return after
	}

	recheck("nothing moved", 0, 0)
	if status, out := inbound(t, railServer(t, f), "nip-y", "in-late", "alice", 1_000); status != http.StatusOK {
		t.Fatalf("inbound = %d %v", status, out)
	}
	recheck("a late inbound", 1, 1_000)
	recheck("the same again", 0, 1_000)
	if err := f.store.UpdateInstruction(ctx, "out", "applied", "", "", ""); err != nil {
		t.Fatal(err)
	}
	recheck("a late answer", 1, 700)

	// Written before the last check but committed after it.
	record("slow", "nip-y", "inbound", "suspense", 5)
	if _, err := f.pool.Exec(ctx, `UPDATE rail_instructions SET updated_at = now() - interval '10 minutes' WHERE id = 'slow'`); err != nil {
		t.Fatal(err)
	}
	last := recheck("a slow commit", 1, 705)

	record("in-today", "nip-t", "inbound", "applied", 50)
	recheck("a day still running", 0, 705)

	for since, want := range map[time.Time]int{{}: 2, last.ClosedAt: 1, last.ClosedAt.Add(time.Second): 0} {
		if got, err := f.store.Cycles(ctx, since, 10); err != nil || len(got) != want {
			t.Errorf("cycles closed since %s = %d, %v; want %d", since, len(got), err, want)
		}
	}
}

// TestADayIsClosedAtItsCutOff, once, when its last session has ended: with what
// moved in each currency, or with nothing if nothing did.
func TestADayIsClosedAtItsCutOff(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	now := time.Now().UTC()
	today := now.Truncate(24 * time.Hour)
	day := func(ago int) time.Time { return today.AddDate(0, 0, -ago) }
	for _, s := range []struct {
		id     string
		day    time.Time
		cutoff time.Time
	}{
		{"busy", day(3), day(2)}, {"quiet", day(2), day(1)}, {"by-hand", day(4), day(3)},
		{"early", day(1), day(1).Add(time.Hour)}, {"late", day(1), now.Add(time.Hour)}, // still open
	} {
		if _, err := f.store.EnsureSession(ctx, s.id, s.day, s.day, s.cutoff); err != nil {
			t.Fatal(err)
		}
	}
	for _, ins := range []transfer.RailInstruction{
		{ID: "in", SessionID: "busy", Direction: "inbound", AmountMinor: 900, Currency: "NGN", Status: "applied"},
		{ID: "out", SessionID: "busy", Direction: "outbound", AmountMinor: 200, Currency: "NGN", Status: "applied"},
		{ID: "refused", SessionID: "busy", Direction: "outbound", AmountMinor: 50, Currency: "NGN", Status: "rejected"},
		{ID: "usd", SessionID: "busy", Direction: "inbound", AmountMinor: 7, Currency: "USD", Status: "applied"},
	} {
		ins.InstructionID = ins.ID
		if _, _, err := f.store.RecordInstruction(ctx, ins); err != nil {
			t.Fatal(err)
		}
	}
	byHand, err := f.store.SettleCycle(ctx, day(4), "NGN")
	if err != nil {
		t.Fatal(err)
	}

	for _, want := range []int{3, 0} { // busy twice and quiet, then nothing left
		if closed, err := f.store.CloseDueCycles(ctx); err != nil || len(closed) != want {
			t.Fatalf("closed %v, %v; want %d", closed, err, want)
		}
	}
	for _, want := range []struct {
		day      time.Time
		currency string
		net      int64
	}{{day(3), "NGN", 700}, {day(3), "USD", 7}, {day(2), "NGN", 0}} {
		if got, err := f.store.Cycle(ctx, want.day, want.currency); err != nil || got.NetPositionMinor != want.net {
			t.Errorf("%s %s closed at %d, %v; want %d", want.day.Format(time.DateOnly), want.currency, got.NetPositionMinor, err, want.net)
		}
	}
	if _, err := f.store.Cycle(ctx, day(1), "NGN"); err == nil {
		t.Error("closed a day with a session still open")
	}
	if got, err := f.store.Cycle(ctx, day(4), "NGN"); err != nil || !got.ClosedAt.Equal(byHand.ClosedAt) {
		t.Errorf("the operator's closing moved from %s to %s, %v", byHand.ClosedAt, got.ClosedAt, err)
	}
}

// TestAQuietDayIsClosedToo: nobody sent or announced anything, so only the
// watcher knows the day exists.
func TestAQuietDayIsClosedToo(t *testing.T) {
	f := newFixture(t)
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		// A cut-off at midnight this morning: the day is over as it opens.
		f.store.WatchCycles(ctx, transfer.NewCalendar(f.store, 0, 0, nil), discard(), 10*time.Millisecond)
	}()
	defer func() { stop(); <-done }()
	day := time.Now().UTC().Truncate(24 * time.Hour)
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if c, err := f.store.Cycle(ctx, day, "NGN"); err == nil {
			if c.NetPositionMinor != 0 {
				t.Fatalf("net = %d on a day nothing moved", c.NetPositionMinor)
			}
			return
		}
	}
	t.Fatal("the day was never closed")
}
