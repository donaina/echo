package telemetry_test

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/donaina/echo/internal/platform/telemetry"
)

var declared = promauto.NewCounter(prometheus.CounterOpts{
	Name: "echo_test_declared_total", Help: "Declared the way the services declare theirs.",
})

// TestAPackagesOwnMetricsAreServed beside those of the HTTP server: the alerts
// read both.
func TestAPackagesOwnMetricsAreServed(t *testing.T) {
	tel, err := telemetry.Setup(context.Background(), telemetry.Options{Service: "test"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tel.Shutdown(context.Background()) }()
	declared.Inc()
	tel.Registry.MustRegister(prometheus.NewGaugeFunc(prometheus.GaugeOpts{
		Name: "echo_test_server_metric", Help: "Declared the way the HTTP server declares its own.",
	}, func() float64 { return 2 }))

	rec := httptest.NewRecorder()
	tel.Metrics.ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	if rec.Code != 200 {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	for _, want := range []string{"echo_test_declared_total 1", "echo_test_server_metric 2", "go_goroutines "} {
		if !strings.Contains(rec.Body.String(), "\n"+want) {
			t.Errorf("/metrics has no %q", want)
		}
	}
}
