package recon_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/donaina/echo/internal/platform/caller"
	"github.com/donaina/echo/internal/recon"
)

// TestTransferClientReadsCycles as the transfer service writes them.
func TestTransferClientReadsCycles(t *testing.T) {
	const cycle = `{"id":"c","business_date":"2026-12-24","currency":"NGN","inbound_minor":9,"outbound_minor":2,"net_position_minor":7,"closed_at":"2026-12-25T01:02:03.456789Z"}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		switch {
		case r.URL.Path == "/rail/settlement" && q.Get("date") == "2026-12-24" && q.Get("currency") == "NGN":
			_, _ = w.Write([]byte(cycle))
		case r.URL.Path == "/settlement/cycles" && q.Get("closed_since") == "2026-12-20T00:00:00Z":
			_, _ = w.Write([]byte(`{"items":[` + cycle + `]}`))
		default:
			http.Error(w, "{}", http.StatusBadRequest)
		}
	}))
	defer srv.Close()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	c, err := recon.NewTransferClient(srv.URL, caller.NewSigner("recon", priv, time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	day := time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC)
	want := recon.Cycle{BusinessDate: day, Currency: "NGN", NetPositionMinor: 7,
		ClosedAt: time.Date(2026, 12, 25, 1, 2, 3, 456789000, time.UTC)}
	if got, err := c.Cycle(context.Background(), day, "NGN"); err != nil || got != want {
		t.Errorf("Cycle = %+v, %v", got, err)
	}
	got, err := c.ClosedSince(context.Background(), time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC))
	if err != nil || len(got) != 1 || got[0] != want {
		t.Errorf("ClosedSince = %+v, %v", got, err)
	}
}
