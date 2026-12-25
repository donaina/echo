//go:build integration

package transfer_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/donaina/echo/internal/transfer"
	"github.com/donaina/echo/internal/transfer/rail"
)

// slowRail is a switch that acts at once and answers late: a transfer named in
// stuck waits for its channel, every other for delay.
type slowRail struct {
	*rail.Simulator
	delay time.Duration

	mu           sync.Mutex
	stuck        map[string]chan struct{}
	sent         map[string]int
	flying, most int
}

func newSlowRail(delay time.Duration) *slowRail {
	return &slowRail{Simulator: rail.NewSimulator(), delay: delay,
		stuck: map[string]chan struct{}{}, sent: map[string]int{}}
}

func (r *slowRail) Transfer(ctx context.Context, req rail.Request) (rail.Result, error) {
	r.mu.Lock()
	r.sent[req.InstructionID]++
	r.flying++
	r.most = max(r.most, r.flying)
	stuck := r.stuck[req.InstructionID]
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		r.flying--
		r.mu.Unlock()
	}()

	res, err := r.Simulator.Transfer(ctx, req)
	late := time.After(r.delay)
	if stuck != nil {
		late = nil
	}
	select {
	case <-ctx.Done():
		return rail.Result{}, ctx.Err()
	case <-stuck:
	case <-late:
	}
	return res, err
}

func (r *slowRail) stick(id string) chan struct{} {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stuck[id] = make(chan struct{})
	return r.stuck[id]
}

func (r *slowRail) sends(id string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.sent[id]
}

func (f *fixture) worker(r rail.Rail) *transfer.Orchestrator {
	cal := transfer.NewCalendar(f.store, 0, 24, nil)
	o := transfer.NewOrchestrator(f.store, f.wallet,
		transfer.NewRailDestination(r, cal, f.store, "000", discard()), discard())
	o.Backoff = time.Millisecond
	o.Poll = 5 * time.Millisecond
	return o
}

// start runs workers until the returned stop, which waits for them.
func start(workers ...*transfer.Orchestrator) (stop func()) {
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	for _, o := range workers {
		wg.Go(func() { o.Run(ctx) })
	}
	return func() { cancel(); wg.Wait() }
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("never happened: %s", what)
}

func (f *fixture) in(t *testing.T, id, state string) func() bool {
	return func() bool {
		s, err := f.store.Get(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		return s.State == state
	}
}

// TestOneSlowAnswerHoldsUpNobody: while the switch sits on one transfer, more
// than a full batch of others is sent and completes, and never more than the
// limit are with the switch at once.
func TestOneSlowAnswerHoldsUpNobody(t *testing.T) {
	f := newFixture(t)
	f.wallet.fund("alice", 100_000)
	r := newSlowRail(20 * time.Millisecond)
	first := f.create(t, "alice", 100)
	answer := r.stick(first.ID)
	o := f.worker(r)
	o.Concurrency = 4
	stop := start(o)
	defer stop()
	eventually(t, "the first is sent", func() bool { return r.sends(first.ID) == 1 })

	var rest []string
	for range 12 {
		rest = append(rest, f.create(t, "alice", 100).ID)
	}
	for _, id := range rest {
		eventually(t, "the others complete", f.in(t, id, transfer.StateCompleted))
	}
	if !f.in(t, first.ID, transfer.StateSending)() {
		t.Fatal("the first moved on without an answer")
	}
	close(answer)
	eventually(t, "the first completes", f.in(t, first.ID, transfer.StateCompleted))
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.most < 2 || r.most > 4 {
		t.Fatalf("%d were with the switch at once, want 2 to 4", r.most)
	}
}

// TestParallelWorkersSendOnce: two workers whose leases run out while the
// switch is thinking take each other's transfers over. Each is still sent
// once and debited once.
func TestParallelWorkersSendOnce(t *testing.T) {
	f := newFixture(t)
	f.wallet.fund("alice", 100_000)
	r := newSlowRail(150 * time.Millisecond)
	var ids []string
	for range 30 {
		ids = append(ids, f.create(t, "alice", 100).ID)
	}
	a, b := f.worker(r), f.worker(r)
	a.Lease, b.Lease = 100*time.Millisecond, 100*time.Millisecond
	stop := start(a, b)
	defer stop()
	for _, id := range ids {
		eventually(t, "every transfer completes", f.in(t, id, transfer.StateCompleted))
		if n := r.sends(id); n != 1 {
			t.Fatalf("sent %d times, want once", n)
		}
	}
	if got := f.wallet.balanceOf("alice"); got != 97_000 {
		t.Fatalf("balance = %d, want 97000", got)
	}
}

// TestSwitchThatNeverAnswersIsAsked: a call with no answer is given up on
// while the claim still holds. The outcome is unknown, so the switch is asked;
// nothing is sent again.
func TestSwitchThatNeverAnswersIsAsked(t *testing.T) {
	f := newFixture(t)
	f.wallet.fund("alice", 1_000)
	r := newSlowRail(0)
	s := f.create(t, "alice", 100)
	r.stick(s.ID)
	o := f.worker(r)
	o.Answer = 50 * time.Millisecond
	stop := start(o)
	defer stop()
	eventually(t, "it completes", f.in(t, s.ID, transfer.StateCompleted))
	if n := r.sends(s.ID); n != 1 {
		t.Fatalf("sent %d times, want once", n)
	}
}

// TestShutdownWaitsForTheSwitch: a worker told to stop hears the answer to
// what it already sent, and records it.
func TestShutdownWaitsForTheSwitch(t *testing.T) {
	f := newFixture(t)
	f.wallet.fund("alice", 1_000)
	r := newSlowRail(0)
	s := f.create(t, "alice", 100)
	answer := r.stick(s.ID)
	stop := start(f.worker(r))
	eventually(t, "it is sent", func() bool { return r.sends(s.ID) == 1 })

	stopped := make(chan struct{})
	go func() { stop(); close(stopped) }()
	select {
	case <-stopped:
		t.Fatal("stopped with a transfer still with the switch")
	case <-time.After(100 * time.Millisecond):
	}
	close(answer)
	<-stopped
	if !f.in(t, s.ID, transfer.StateApplied)() {
		t.Fatal("the switch's answer was not recorded")
	}
}
