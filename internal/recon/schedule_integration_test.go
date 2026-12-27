//go:build integration

package recon_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/donaina/echo/internal/recon"
)

// gauge reads a served gauge whose labels include every pair given.
func gauge(t *testing.T, name string, labels map[string]string) float64 {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range families {
		for _, m := range f.GetMetric() {
			match := 0
			for _, l := range m.GetLabel() {
				if labels[l.GetName()] == l.GetValue() {
					match++
				}
			}
			if f.GetName() == name && match == len(labels) {
				return m.GetGauge().GetValue()
			}
		}
	}
	t.Fatalf("%s%v is not served", name, labels)
	return 0
}

// flakyStatement is a core whose statement can be out of reach.
type flakyStatement struct{ down bool }

func (f *flakyStatement) Day(context.Context, time.Time, string) ([]recon.CoreEntry, error) {
	if f.down {
		return nil, errors.New("the core is down")
	}
	return nil, nil
}

type rig struct {
	t     *testing.T
	sched *recon.Scheduler
	pool  *pgxpool.Pool
	now   time.Time // noon, so that no test straddles midnight
	core  *flakyStatement
	svc   *recon.Service
}

// newRig is a service whose first runs were made the given number of days ago,
// with a daily run due at one in the morning.
func newRig(t *testing.T, daysAgo int) *rig {
	t.Helper()
	_, store, pool := setup(t, nil, nil)
	core := &flakyStatement{}
	svc := recon.NewService(store, fakePayments(nil), core)
	sched := recon.NewScheduler(svc, slog.New(slog.NewTextHandler(io.Discard, nil)))
	sched.DailyHourUTC = 1
	r := &rig{t: t, sched: sched, pool: pool, core: core, svc: svc,
		now: time.Now().UTC().Truncate(24 * time.Hour).Add(12 * time.Hour)}
	r.exec(`INSERT INTO recon_runs (id, kind, business_date, currency, status, started_at)
		VALUES ('first', 'core-intraday', $1::date, 'NGN', 'succeeded', $1),
		('first-rail', 'rail-intraday', $1::date, 'NGN', 'succeeded', $1)`, r.now.AddDate(0, 0, -daysAgo))
	return r
}

func (r *rig) exec(sql string, args ...any) {
	r.t.Helper()
	if _, err := r.pool.Exec(context.Background(), sql, args...); err != nil {
		r.t.Fatal(err)
	}
}

// tick is one minute of the scheduler. What it ran is dated by the rig's clock.
func (r *rig) tick() {
	r.t.Helper()
	r.sched.RunMissingDays(context.Background(), r.now)
	r.exec(`UPDATE recon_runs SET started_at = $1 WHERE started_at > $1 OR
		(kind LIKE '%-daily' AND started_at > now() - interval '1 minute')`, r.now)
	if err := r.sched.Report(context.Background(), r.now); err != nil {
		r.t.Fatal(err)
	}
}

func (r *rig) want(step string, runs, missing int) {
	r.t.Helper()
	var n int
	if err := r.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM recon_runs WHERE kind = 'core-daily'`).Scan(&n); err != nil {
		r.t.Fatal(err)
	}
	got := gauge(r.t, "echo_recon_days_missing", map[string]string{"kind": "core-daily"})
	if n != runs || got != float64(missing) {
		r.t.Fatalf("%s: %d runs and %v days missing, want %d and %d", step, n, got, runs, missing)
	}
}

// TestAFailedDayIsTriedUntilItSucceeds: the day used to be tried once, so a core
// that was down for that minute was never reconciled for it.
func TestAFailedDayIsTriedUntilItSucceeds(t *testing.T) {
	r := newRig(t, 1)
	r.core.down = true
	r.tick()
	r.want("the core is down", 1, 1)
	r.now = r.now.Add(5 * time.Minute)
	r.tick()
	r.want("too soon to try again", 1, 1)
	r.now = r.now.Add(15 * time.Minute)
	r.tick()
	r.want("still down", 2, 1)
	r.core.down = false
	r.now = r.now.Add(15 * time.Minute)
	r.tick()
	r.want("back", 3, 0)
	r.now = r.now.Add(time.Hour)
	r.tick()
	r.want("done", 3, 0)
}

// TestDaysMissedWhileDownAreReconciled, and none from before the service ran.
func TestDaysMissedWhileDownAreReconciled(t *testing.T) {
	r := newRig(t, 3)
	r.tick()
	r.want("three days", 3, 0)
}

// TestANewServiceHasNoDaysToAnswerFor: nothing was settled on the day before it
// was installed, so looking for that day would raise an alarm nobody can clear.
func TestANewServiceHasNoDaysToAnswerFor(t *testing.T) {
	r := newRig(t, 0)
	r.tick()
	r.want("installed today", 0, 0)
	if _, err := r.svc.Run(context.Background(), recon.RunOptions{
		Kind: "core-daily", BusinessDate: r.now.AddDate(0, 0, -20), Currency: "NGN"}); err != nil {
		t.Fatal(err)
	}
	r.tick()
	r.want("an old date run by hand asks only for yesterday", 2, 0)
}

// TestADayIsNotDueBeforeItsCutOff, nor is it done by a run made too early.
func TestADayIsNotDueBeforeItsCutOff(t *testing.T) {
	r := newRig(t, 1)
	r.sched.DailyHourUTC = 13
	yesterday := r.now.Truncate(24*time.Hour).AddDate(0, 0, -1)
	if _, err := r.svc.Run(context.Background(), recon.RunOptions{
		Kind: "core-daily", BusinessDate: yesterday, Currency: "NGN"}); err != nil {
		t.Fatal(err)
	}
	r.tick()
	r.want("run by hand before the cut-off", 1, 0)
	r.now = r.now.Add(61 * time.Minute)
	r.tick()
	r.want("after the cut-off", 2, 0)
}

// TestARailDayIsTriedUntilItsCycleIsClosed.
func TestARailDayIsTriedUntilItsCycleIsClosed(t *testing.T) {
	r := newRig(t, 1)
	r.sched.Rail = true
	rail := map[string]string{"kind": "rail-daily"}
	r.svc.WithRail(cycleBook{}, fakeLedger{})
	r.tick()
	if got := gauge(t, "echo_recon_days_missing", rail); got != 1 {
		t.Fatalf("%v rail days missing, want 1", got)
	}
	r.svc.WithRail(fakeCycle{}, fakeLedger{})
	r.now = r.now.Add(16 * time.Minute)
	r.tick()
	if got := gauge(t, "echo_recon_days_missing", rail); got != 0 {
		t.Fatalf("%v rail days missing after its cycle closed, want 0", got)
	}
}

// TestIntradayAgeCountsFromTheLastSuccess, not from the last attempt.
func TestIntradayAgeCountsFromTheLastSuccess(t *testing.T) {
	r := newRig(t, 1)
	age := func() float64 {
		if err := r.sched.Report(context.Background(), r.now); err != nil {
			t.Fatal(err)
		}
		return gauge(t, "echo_recon_intraday_age_seconds", nil)
	}
	r.exec(`UPDATE recon_runs SET started_at = now() - interval '2 hours', finished_at = now() - interval '2 hours'`)
	r.core.down = true
	if _, err := r.svc.Run(context.Background(), recon.RunOptions{
		Kind: "core-intraday", BusinessDate: r.now, Currency: "NGN"}); err == nil {
		t.Fatal("the run did not fail")
	}
	if got := age(); got < 7_100 || got > 7_300 {
		t.Fatalf("age = %vs, want about two hours", got)
	}
	r.exec(`UPDATE recon_runs SET status = 'failed'`)
	if got := age(); got < 7_100 {
		t.Fatalf("age = %vs when none has succeeded, want about two hours", got)
	}
}

// TestBreakAgeClearsWhenResolved: the oldest unresolved break is what is late.
func TestBreakAgeClearsWhenResolved(t *testing.T) {
	r := newRig(t, 1)
	r.exec(`INSERT INTO breaks (id, run_id, kind, severity, reference_number, opened_at) VALUES
		('b1', 'first', 'missing-in-core', 'high', 'ECHO-1', now() - interval '25 hours'),
		('b2', 'first', 'missing-in-core', 'high', 'ECHO-2', now())`)
	labels := map[string]string{"kind": "missing-in-core", "severity": "high"}
	check := func(step string, open, oldest float64) {
		t.Helper()
		if err := r.sched.Report(context.Background(), r.now); err != nil {
			t.Fatal(err)
		}
		n, age := gauge(t, "echo_recon_breaks_open", labels), gauge(t, "echo_recon_break_oldest_seconds", labels)
		if n != open || age < oldest || age > oldest+300 {
			t.Fatalf("%s: %v open, oldest %vs; want %v and %v", step, n, age, open, oldest)
		}
	}
	check("both open", 2, 90_000)
	if _, err := r.svc.Assign(context.Background(), "b1", "ops", "ops-alice"); err != nil {
		t.Fatal(err)
	}
	check("the old one assigned", 2, 90_000)
	for i, id := range []string{"b1", "b2"} {
		if _, err := r.svc.Resolve(context.Background(), id, "ops", "found", map[string]any{"ref": "x"}); err != nil {
			t.Fatal(err)
		}
		check("resolved "+id, float64(1-i), 0)
	}
}
