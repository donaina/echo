package transfer

import (
	"context"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

var sagaStateGauge = promauto.NewGaugeVec(prometheus.GaugeOpts{
	Name: "echo_transfer_sagas_by_state",
	Help: "Transfers currently in each saga state.",
}, []string{"state"})

var sagaOldestGauge = promauto.NewGaugeVec(prometheus.GaugeOpts{
	Name: "echo_transfer_saga_oldest_seconds",
	Help: "How long the oldest saga in each non-terminal state has been in it.",
}, []string{"state"})

// sagaStates is every state the gauges report, so a state that empties reads
// zero rather than keeping its last value.
var sagaStates = []string{
	StateReceived, StateReserved, StateSending, StateResolving,
	StateApplied, StateReleasing, StateDebited, StateCompensating,
	StateCompleted, StateFailed,
}

// ReportStates refreshes the state gauge until ctx ends. The gauge is the
// money-path dashboard's shape: a stack that does not drain out of one state
// is the story of an incident, and the alert reads this.
func (s *Store) ReportStates(ctx context.Context, every time.Duration) {
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		_ = s.RefreshStates(ctx) // readiness and the dashboard show the outage
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// RefreshStates sets the state gauges once. On error they keep their last
// values: a stale gauge is honest, a zeroed one would clear a real alert.
func (s *Store) RefreshStates(ctx context.Context) error {
	rows, err := s.q.SagaStates(ctx)
	if err != nil {
		return err
	}
	counts := make(map[string]float64, len(sagaStates))
	oldest := make(map[string]float64, len(sagaStates))
	for _, r := range rows {
		counts[r.State] = float64(r.Total)
		oldest[r.State] = r.OldestSeconds
	}
	for _, state := range sagaStates {
		sagaStateGauge.WithLabelValues(state).Set(counts[state])
		if state != StateCompleted && state != StateFailed {
			sagaOldestGauge.WithLabelValues(state).Set(oldest[state])
		}
	}
	return nil
}
