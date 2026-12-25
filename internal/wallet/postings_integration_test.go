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

// TestBlockedPostingsDoNotHoldUpTheRest: more unmapped postings than the worker
// takes in one batch have been due for longer, and a mapped one still goes out.
func TestBlockedPostingsDoNotHoldUpTheRest(t *testing.T) {
	s, pool := setup(t)
	ctx := context.Background()
	mustSystemAccount(t, s, ledger.AccountSettlement)
	unmapped := openAccount(t, s, ledger.AccountWallet, strPtr("user-bob"))
	alice := openAccount(t, s, ledger.AccountWallet, strPtr("user-alice"))
	mock := posting.NewMock()
	worker := newWorker(t, s, mock)
	worker.BatchSize = 3
	for range worker.BatchSize + 1 {
		if _, err := s.Fund(ctx, operator(), unmapped.ID, 1_000, "NGN", "", "ref", "corr"); err != nil {
			t.Fatalf("Fund: %v", err)
		}
	}
	if _, err := pool.Exec(ctx, `UPDATE postings SET next_attempt_at = now() - interval '1 minute'`); err != nil {
		t.Fatalf("make them due: %v", err)
	}
	if _, err := s.UpsertMapping(ctx, alice.ID, "core-alice", "savings"); err != nil {
		t.Fatalf("UpsertMapping: %v", err)
	}
	tx, err := s.Fund(ctx, operator(), alice.ID, 1_000, "NGN", "", "ref", "corr")
	if err != nil {
		t.Fatalf("Fund: %v", err)
	}
	if _, err := worker.Once(ctx); err != nil {
		t.Fatalf("Once: %v", err)
	}
	if p := postingFor(t, s, tx.ID); p.Status != "posted" {
		t.Fatalf("posting status = %q, want posted ahead of the blocked ones", p.Status)
	}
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

// capturedTransfer is a mapped wallet with one outbound transfer captured.
func capturedTransfer(t *testing.T) (*wallet.Store, *pgxpool.Pool, ledger.Account, ledger.Transaction) {
	t.Helper()
	s, pool, alice, id := heldWallet(t, time.Hour)
	ctx := context.Background()
	if _, err := s.UpsertMapping(ctx, alice.ID, coreRef, "savings"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CommitHold(ctx, saga(alice), id); err != nil {
		t.Fatal(err)
	}
	_, tx, err := s.Capture(ctx, saga(alice), id, "rail", timeNowAddDate(-1))
	if err != nil {
		t.Fatal(err)
	}
	if _, again, err := s.Capture(ctx, saga(alice), id, "rail", timeNowAddDate(-1)); err != nil || again.ID != tx.ID {
		t.Fatalf("repeated capture = %s, %v", again.ID, err)
	}
	return s, pool, alice, tx
}

func work(t *testing.T, w *wallet.PostingWorker) {
	t.Helper()
	if _, err := w.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// customerLeg is what the core was told happened to the customer.
func customerLeg(t *testing.T, op posting.Operation) string {
	t.Helper()
	for _, l := range op.Entries {
		if l.Role == "customer" && l.AmountMinor == op.AmountMinor {
			return l.Direction
		}
	}
	t.Fatalf("no customer leg in %+v", op)
	return ""
}

func countPostings(t *testing.T, pool *pgxpool.Pool, account string) (n int) {
	t.Helper()
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM postings WHERE account_id = $1`, account).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// TestOutboundTransferPosts: the core hears of money that left by a transfer,
// once, on the day it was booked even when it settles on an earlier one.
func TestOutboundTransferPosts(t *testing.T) {
	s, pool, alice, tx := capturedTransfer(t)
	p := postingFor(t, s, tx.ID)
	if p.OperationType != "withdraw-wallet" || p.AmountMinor != 100 || p.AccountID != alice.ID {
		t.Fatalf("posting = %+v", p)
	}
	if day := tx.OccurredAt.Format("2006-01-02"); p.ValueDate.Format("2006-01-02") != day {
		t.Errorf("posted for %s, want the day it was booked, %s", p.ValueDate.Format("2006-01-02"), day)
	}
	if n := countPostings(t, pool, alice.ID); n != 1 {
		t.Errorf("%d postings after a repeated capture, want 1", n)
	}
	mock := posting.NewMock()
	work(t, newWorker(t, s, mock))
	op, booked := mock.Booked(p.ReferenceNumber)
	if !booked || customerLeg(t, op) != "debit" || op.CoreAccountRef != coreRef {
		t.Fatalf("the core booked %+v (%v), want the customer debited", op, booked)
	}
}

// TestReversedTransferPostsItsReversal, naming the operation it undoes, and
// only once the core has answered for that one.
func TestReversedTransferPostsItsReversal(t *testing.T) {
	s, pool, alice, tx := capturedTransfer(t)
	ctx := context.Background()
	original := postingFor(t, s, tx.ID)
	mock := posting.NewMock()
	mock.Script(original.ReferenceNumber, posting.Unknown)
	worker := newWorker(t, s, mock)
	work(t, worker)

	back, err := s.Reverse(ctx, saga(alice), tx.ID, "corr", "destination rejected", time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	reversal := postingFor(t, s, back.ID)
	work(t, worker)
	if _, sent := mock.Booked(reversal.ReferenceNumber); sent {
		t.Fatal("reversed at the core before it answered for the original")
	}

	mock.OnEnquiry(original.ReferenceNumber, posting.Posted)
	forceDue(t, pool, tx.ID)
	work(t, worker)
	forceDue(t, pool, back.ID)
	work(t, worker)
	op, sent := mock.Booked(reversal.ReferenceNumber)
	if !sent || op.OperationType != "reversal" || op.ReversesReference != original.ReferenceNumber ||
		op.AmountMinor != 100 || customerLeg(t, op) != "credit" {
		t.Fatalf("the core booked %+v (%v), want the customer credited back", op, sent)
	}
}

// TestReversalOfARefusedPostingIsCanceled: the core has nothing to undo, and
// sending it would credit the customer there for a debit it never made.
func TestReversalOfARefusedPostingIsCanceled(t *testing.T) {
	s, _, alice, tx := capturedTransfer(t)
	original := postingFor(t, s, tx.ID)
	mock := posting.NewMock()
	mock.Script(original.ReferenceNumber, posting.Rejected)
	worker := newWorker(t, s, mock)
	work(t, worker)

	back, err := s.Reverse(context.Background(), saga(alice), tx.ID, "corr", "destination rejected", time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	work(t, worker)
	reversal := postingFor(t, s, back.ID)
	if _, sent := mock.Booked(reversal.ReferenceNumber); sent || reversal.Status != "canceled" {
		t.Fatalf("reversal = %s, sent %v; want canceled and never sent", reversal.Status, sent)
	}
}

// TestReversingWhatNeverPosted, such as a capture from before captures posted,
// tells the core nothing.
func TestReversingWhatNeverPosted(t *testing.T) {
	s, pool, alice, tx := capturedTransfer(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `DELETE FROM postings WHERE transaction_id = $1`, tx.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Reverse(ctx, saga(alice), tx.ID, "corr", "destination rejected", time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if n := countPostings(t, pool, alice.ID); n != 0 {
		t.Errorf("%d postings, want none", n)
	}
}
