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

// ReportStates refreshes the state gauge until ctx ends. The gauge is the
// money-path dashboard's shape: a stack that does not drain out of one state
// is the story of an incident, and the alert reads this.
func (s *Store) ReportStates(ctx context.Context, every time.Duration) {
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		s.refreshStates(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (s *Store) refreshStates(ctx context.Context) {
	rows, err := s.q.SagaStates(ctx)
	if err != nil {
		return // readiness and the dashboard show the outage; a stale gauge is honest
	}
	for _, r := range rows {
		sagaStateGauge.WithLabelValues(r.State).Set(float64(r.Total))
	}
}
