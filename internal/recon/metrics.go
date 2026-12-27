package recon

import (
	"context"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// All of these are read from the database rather than counted as things
// happen, so that a restart forgets nothing.
var (
	daysMissing = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "echo_recon_days_missing",
		Help: "Past business dates whose daily run is due and has not succeeded.",
	}, []string{"kind"})

	intradayAge = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "echo_recon_intraday_age_seconds",
		Help: "How long ago the last successful intraday run finished.",
	})

	breaksOpen = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "echo_recon_breaks_open",
		Help: "Breaks nobody has resolved.",
	}, []string{"kind", "severity"})

	breakOldest = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "echo_recon_break_oldest_seconds",
		Help: "How long the oldest unresolved break has been open.",
	}, []string{"kind", "severity"})
)

// Report sets the gauges of runs and breaks once. On error they keep their
// last values: a stale gauge is honest, a zeroed one would clear a real alert.
func (s *Scheduler) Report(ctx context.Context, now time.Time) error {
	for _, kind := range s.dailyKinds() {
		days, err := s.svc.store.daysWithoutRun(ctx, kind, s.Currency, s.DailyHourUTC, now)
		if err != nil {
			return err
		}
		daysMissing.WithLabelValues(kind).Set(float64(len(days)))
	}
	age, err := s.svc.store.q.IntradayAge(ctx)
	if err != nil {
		return err
	}
	intradayAge.Set(age)
	rows, err := s.svc.store.q.BreakAges(ctx)
	if err != nil {
		return err
	}
	for _, r := range rows {
		breaksOpen.WithLabelValues(r.Kind, r.Severity).Set(float64(r.Open))
		breakOldest.WithLabelValues(r.Kind, r.Severity).Set(r.OldestSeconds)
	}
	return nil
}
