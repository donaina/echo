//go:build integration

package wallet_test

import (
	"time"

	"context"
	"github.com/jackc/pgx/v5/pgxpool"
	"io"
	"log/slog"
	"testing"

	"github.com/donaina/echo/internal/ledger"
	"github.com/donaina/echo/internal/wallet"
	"github.com/donaina/echo/internal/wallet/posting"
)

const coreRef = "0001234567"

func newWorker(t *testing.T, store *wallet.Store, poster posting.Poster) *wallet.PostingWorker {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	w := wallet.NewPostingWorker(store, poster, logger)
	w.BatchSize = 50
	return w
}

func postingFor(t *testing.T, store *wallet.Store, transactionID string) wallet.PostingRow {
	t.Helper()
	rows, err := store.PostingsBetween(context.Background(),
		timeNowAddDate(-1), timeNowAddDate(1), "NGN")
	if err != nil {
		t.Fatalf("PostingsBetween: %v", err)
	}
	for _, p := range rows {
		if p.TransactionID == transactionID {
			return p
		}
	}
	t.Fatalf("no posting for transaction %s", transactionID)
	return wallet.PostingRow{}
}

// TestPostingBlockedWithoutMapping proves an operation fails closed when the
// account has no core reference, and posts once onboarding provides one.
func TestPostingBlockedWithoutMapping(t *testing.T) {
	s, pool := setup(t)
	ctx := context.Background()
	settlement := mustSystemAccount(t, s, ledger.AccountSettlement)
	alice := openAccount(t, s, ledger.AccountWallet, strPtr("user-alice"))

	tx, err := s.Fund(ctx, operator(), alice.ID, 1_000, "NGN", "", "ref", "corr")
	if err != nil {
		t.Fatalf("Fund: %v", err)
	}
	p := postingFor(t, s, tx.ID)
	if p.Status != "blocked" {
		t.Fatalf("posting status = %q, want blocked without a mapping", p.Status)
	}

	mock := posting.NewMock()
	worker := newWorker(t, s, mock)
	if _, err := worker.Once(ctx); err != nil {
		t.Fatalf("Once: %v", err)
	}
	if again := postingFor(t, s, tx.ID); again.Status != "blocked" {
		t.Fatalf("posting status = %q, want still blocked", again.Status)
	}

	if _, err := s.UpsertMapping(ctx, alice.ID, coreRef, "savings"); err != nil {
		t.Fatalf("UpsertMapping: %v", err)
	}
	forceDue(t, pool, tx.ID)
	if _, err := worker.Once(ctx); err != nil {
		t.Fatalf("Once: %v", err)
	}
	if after := postingFor(t, s, tx.ID); after.Status != "posted" {
		t.Fatalf("posting status = %q, want posted once mapped", after.Status)
	}
	if _, booked := mock.Booked(p.ReferenceNumber); !booked {
		t.Fatal("the core never saw the operation")
	}
	_ = settlement
}

// TestPostingUnknownThenEnquiryResolves is Article VII at the core seam: an
// unanswered operation is enquired about, never re-posted blindly, and the
// truth decides its status.
func TestPostingUnknownThenEnquiryResolves(t *testing.T) {
	s, pool := setup(t)
	ctx := context.Background()
	alice := openAccount(t, s, ledger.AccountWallet, strPtr("user-alice"))
	if _, err := s.UpsertMapping(ctx, alice.ID, coreRef, "savings"); err != nil {
		t.Fatalf("UpsertMapping: %v", err)
	}

	tx, err := s.Fund(ctx, operator(), alice.ID, 2_000, "NGN", "", "ref", "corr")
	if err != nil {
		t.Fatalf("Fund: %v", err)
	}
	p := postingFor(t, s, tx.ID)

	mock := posting.NewMock()
	mock.Script(p.ReferenceNumber, posting.Unknown)
	mock.OnEnquiry(p.ReferenceNumber, posting.Posted)

	worker := newWorker(t, s, mock)
	if _, err := worker.Once(ctx); err != nil {
		t.Fatalf("Once: %v", err)
	}
	if got := postingFor(t, s, tx.ID); got.Status != "unknown" {
		t.Fatalf("status after unknown = %q", got.Status)
	}

	forceDue(t, pool, tx.ID)
	if _, err := worker.Once(ctx); err != nil {
		t.Fatalf("Once: %v", err)
	}
	if got := postingFor(t, s, tx.ID); got.Status != "resolved-posted" {
		t.Fatalf("status after enquiry = %q, want resolved-posted", got.Status)
	}
}

// TestPostingRejectionFreezesTheAccount is the critical path: the ledger has
// money the core refused, so the account stops moving and the posting says why.
func TestPostingRejectionFreezesTheAccount(t *testing.T) {
	s, _ := setup(t)
	ctx := context.Background()
	alice := openAccount(t, s, ledger.AccountWallet, strPtr("user-alice"))
	if _, err := s.UpsertMapping(ctx, alice.ID, coreRef, "savings"); err != nil {
		t.Fatalf("UpsertMapping: %v", err)
	}
	tx, err := s.Fund(ctx, operator(), alice.ID, 1_500, "NGN", "", "ref", "corr")
	if err != nil {
		t.Fatalf("Fund: %v", err)
	}
	p := postingFor(t, s, tx.ID)

	mock := posting.NewMock()
	mock.Script(p.ReferenceNumber, posting.Rejected)
	worker := newWorker(t, s, mock)
	if _, err := worker.Once(ctx); err != nil {
		t.Fatalf("Once: %v", err)
	}

	if got := postingFor(t, s, tx.ID); got.Status != "rejected" {
		t.Fatalf("status = %q, want rejected", got.Status)
	}
	view, err := s.Wallet(ctx, operator(), alice.ID)
	if err != nil {
		t.Fatalf("Wallet: %v", err)
	}
	if view.Account.Status != ledger.StatusFrozen {
		t.Fatalf("account status = %q, want frozen after a core rejection", view.Account.Status)
	}
}

// TestInternalTransferDoesNotPost: money that stays inside the platform is not
// the core's business.
func TestInternalTransferDoesNotPost(t *testing.T) {
	s, _ := setup(t)
	ctx := context.Background()
	settlement := mustSystemAccount(t, s, ledger.AccountSettlement)
	alice := openAccount(t, s, ledger.AccountWallet, strPtr("user-alice"))
	bob := openAccount(t, s, ledger.AccountWallet, strPtr("user-bob"))
	fund(t, s, settlement, alice, 5_000)

	tx, err := s.InternalTransfer(ctx, asOwner(alice), alice.ID, bob.ID, 1_000, "NGN", "rent", "corr")
	if err != nil {
		t.Fatalf("InternalTransfer: %v", err)
	}
	rows, err := s.PostingsBetween(ctx, timeNowAddDate(-1), timeNowAddDate(1), "NGN")
	if err != nil {
		t.Fatalf("PostingsBetween: %v", err)
	}
	for _, p := range rows {
		if p.TransactionID == tx.ID {
			t.Fatal("an internal transfer created a core posting")
		}
	}
}

func timeNowAddDate(days int) time.Time {
	return time.Now().UTC().AddDate(0, 0, days)
}

// forceDue moves a posting's next attempt into the past, standing in for a
// worker's backoff elapsing.
func forceDue(t *testing.T, pool *pgxpool.Pool, transactionID string) {
	t.Helper()
	if _, err := pool.Exec(context.Background(),
		`UPDATE postings SET next_attempt_at = now() WHERE transaction_id = $1`,
		transactionID); err != nil {
		t.Fatalf("make due: %v", err)
	}
}
