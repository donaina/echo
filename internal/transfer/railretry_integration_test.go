//go:build integration

package transfer_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/donaina/echo/internal/transfer"
)

type flakyWallet struct {
	*fakeWallet
	mu    sync.Mutex
	fails int // how many RailCredit calls fail before succeeding
}

func (w *flakyWallet) RailCredit(ctx context.Context, accountID string, amount int64, currency, instruction, reference string, fallback bool, on time.Time) (string, error) {
	w.mu.Lock()
	if w.fails > 0 {
		w.fails--
		w.mu.Unlock()
		return "", errors.New("wallet is unavailable")
	}
	w.mu.Unlock()
	return w.fakeWallet.RailCredit(ctx, accountID, amount, currency, instruction, reference, fallback, on)
}

// TestInboundRetryAfterAWalletFailureCreditsOnce is the case the switch
// actually creates: the first delivery could not be booked, it retries, and
// the retry must land the instruction as applied and credit once.
func TestInboundRetryAfterAWalletFailureCreditsOnce(t *testing.T) {
	f := newFixture(t)
	openSession(t, f, "nip-s1")
	wallet := &flakyWallet{fakeWallet: f.wallet, fails: 1}
	api := transfer.NewRailAPI(f.store, wallet, railToken, discard())
	mux := http.NewServeMux()
	mux.Handle("POST /rail/inbound", api.RequireToken(http.HandlerFunc(api.Inbound)))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	status, _ := inbound(t, srv, "nip-s1", "instr-9", "alice", 700)
	if status != http.StatusServiceUnavailable {
		t.Fatalf("first delivery = %d, want a retryable failure", status)
	}

	status, out := inbound(t, srv, "nip-s1", "instr-9", "alice", 700)
	if status != http.StatusOK || out["status"] != "applied" {
		t.Fatalf("retry = %d %v", status, out)
	}
	if got := f.wallet.balanceOf("alice"); got != 700 {
		t.Fatalf("alice = %d, want 700 once", got)
	}

	ins, err := f.store.Instruction(context.Background(), "nip-s1", "inbound", "instr-9")
	if err != nil {
		t.Fatalf("Instruction: %v", err)
	}
	if ins.Status != "applied" {
		t.Fatalf("instruction status = %q after a successful retry", ins.Status)
	}
}
