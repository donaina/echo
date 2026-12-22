//go:build integration

package wallet_test

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/oklog/ulid/v2"

	"github.com/donaina/echo/internal/ledger"
	apperr "github.com/donaina/echo/internal/platform/errors"
	"github.com/donaina/echo/internal/wallet"
)

func heldWallet(t *testing.T, ttl time.Duration) (*wallet.Store, *pgxpool.Pool, ledger.Account, string) {
	t.Helper()
	s, pool := setup(t)
	settlement := mustSystemAccount(t, s, ledger.AccountSettlement)
	owner := "user-alice"
	alice := openAccount(t, s, ledger.AccountWallet, &owner)
	fund(t, s, settlement, alice, 1_000)
	return s, pool, alice, hold(t, s, alice, 100, ttl)
}

func hold(t *testing.T, s *wallet.Store, acc ledger.Account, amount ledger.AmountMinor, ttl time.Duration) string {
	t.Helper()
	id := ulid.Make().String()
	if _, err := s.PlaceHold(context.Background(), saga(acc), id, acc.ID, amount, "NGN", "", ttl); err != nil {
		t.Fatalf("PlaceHold: %v", err)
	}
	return id
}

func freeze(t *testing.T, pool *pgxpool.Pool, acc ledger.Account) {
	t.Helper()
	if _, err := pool.Exec(context.Background(),
		`UPDATE accounts SET status = 'frozen' WHERE id = $1`, acc.ID); err != nil {
		t.Fatal(err)
	}
}

// TestCommittedHoldDoesNotExpire: once an instruction may have been sent, a
// hold that lapsed would let the customer spend money the switch pays out.
func TestCommittedHoldDoesNotExpire(t *testing.T) {
	s, _, alice, id := heldWallet(t, time.Millisecond)
	ctx := context.Background()
	lapsing := hold(t, s, alice, 50, time.Millisecond)

	committed, err := s.CommitHold(ctx, saga(alice), id)
	if err != nil || committed.Status != ledger.HoldOpen || committed.CommittedAt == nil {
		t.Fatalf("CommitHold = %+v, %v; want open and committed", committed, err)
	}
	time.Sleep(5 * time.Millisecond)
	if n, err := s.ExpireHolds(ctx); err != nil || n != 1 {
		t.Fatalf("expired %d (%v), want only the uncommitted hold", n, err)
	}
	if avail, _ := s.Available(ctx, alice.ID); avail != 900 {
		t.Fatalf("available = %d, want 900: the committed hold still reserves", avail)
	}
	if again, err := s.CommitHold(ctx, saga(alice), id); err != nil || !again.CommittedAt.Equal(*committed.CommittedAt) {
		t.Fatalf("second CommitHold = %+v, %v; want the first commit", again, err)
	}
	if _, err := s.CommitHold(ctx, saga(alice), lapsing); !hasCode(err, apperr.Conflict) {
		t.Fatalf("committing an expired hold = %v, want conflict", err)
	}
	if h, err := s.Release(ctx, saga(alice), id); err != nil || h.Status != ledger.HoldReleased {
		t.Fatalf("Release = %+v, %v: a refused transfer returns the money", h, err)
	}
	if _, err := s.CommitHold(ctx, saga(alice), id); !hasCode(err, apperr.Conflict) {
		t.Fatalf("committing a released hold = %v, want conflict", err)
	}
}

// TestCommitRacesExpiry: the sweeper and the saga meet on the same hold. One
// wins, and a hold reported committed is never expired.
func TestCommitRacesExpiry(t *testing.T) {
	s, pool, alice, _ := heldWallet(t, time.Hour)
	ctx := context.Background()
	ids := make([]string, 40)
	for i := range ids {
		ids[i] = hold(t, s, alice, 1, time.Millisecond)
	}
	time.Sleep(5 * time.Millisecond)

	stop, swept := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(swept)
		for {
			select {
			case <-stop:
				return
			default:
				_, _ = s.ExpireHolds(ctx)
			}
		}
	}()
	for _, id := range ids {
		_, err := s.CommitHold(ctx, saga(alice), id)
		if err != nil && !hasCode(err, apperr.Conflict) {
			t.Errorf("CommitHold: %v", err)
		}
		var status string
		if qerr := pool.QueryRow(ctx, `SELECT status FROM holds WHERE id = $1`, id).Scan(&status); qerr != nil {
			t.Error(qerr)
		}
		if want := map[bool]string{true: "open", false: "expired"}[err == nil]; status != want {
			t.Errorf("commit error %v left the hold %s, want %s", err, status, want)
		}
	}
	close(stop)
	<-swept
}

// TestCommittedHoldIsCapturedWhateverTheAccountStatus: the switch has paid, so
// the debit records a fact. Freezing the account cannot undo it.
func TestCommittedHoldIsCapturedWhateverTheAccountStatus(t *testing.T) {
	s, pool, alice, id := heldWallet(t, time.Hour)
	ctx := context.Background()
	uncommitted := hold(t, s, alice, 50, time.Hour)
	if _, err := s.CommitHold(ctx, saga(alice), id); err != nil {
		t.Fatal(err)
	}
	freeze(t, pool, alice)

	if _, err := s.CommitHold(ctx, saga(alice), uncommitted); !hasCode(err, apperr.AccountFrozen) {
		t.Fatalf("committing on a frozen account = %v, want account_frozen: nothing was sent", err)
	}
	if _, _, err := s.Capture(ctx, saga(alice), uncommitted, "rail", time.Time{}); !hasCode(err, apperr.AccountFrozen) {
		t.Fatalf("capturing an uncommitted hold = %v, want account_frozen", err)
	}
	if _, err := s.CommitHold(ctx, saga(alice), id); err != nil {
		t.Fatalf("repeating a commit after the freeze = %v, want the first answer", err)
	}
	h, tx, err := s.Capture(ctx, saga(alice), id, "rail", time.Time{})
	if err != nil || h.Status != ledger.HoldCaptured {
		t.Fatalf("Capture = %+v, %v", h, err)
	}
	if b, _ := s.Balance(ctx, alice.ID); b != 900 {
		t.Fatalf("balance = %d, want 900", b)
	}
	// A saga that captured before it learned to commit asks afterwards.
	after, err := s.CommitHold(ctx, saga(alice), id)
	if err != nil || after.Status != ledger.HoldCaptured || after.TransactionID == nil || *after.TransactionID != tx.ID {
		t.Fatalf("committing a captured hold = %+v, %v; want it reported captured", after, err)
	}
}

func TestCommitIsTheSagasAlone(t *testing.T) {
	s, _, alice, id := heldWallet(t, time.Hour)
	ctx := context.Background()
	if _, err := s.CommitHold(ctx, asOwner(alice), id); !hasCode(err, apperr.Forbidden) {
		t.Fatalf("an owner committing = %v, want forbidden", err)
	}
	back := operator()
	back.Scopes = append(back.Scopes, "command:execute")
	review, err := s.PlaceReviewHold(ctx, back, ulid.Make().String(), alice.ID, 10, "NGN", "case")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CommitHold(ctx, saga(alice), review.ID); !hasCode(err, apperr.Conflict) {
		t.Fatalf("committing a review hold = %v, want conflict", err)
	}
	if _, err := s.CommitHold(ctx, saga(alice), "nobody"); !hasCode(err, apperr.Conflict) {
		t.Fatalf("committing an unknown hold = %v, want conflict", err)
	}
}

// TestCaptureBelongsToItsBusinessDate: a transfer the switch applied before
// midnight and the wallet captured after it is the earlier day's settlement.
func TestCaptureBelongsToItsBusinessDate(t *testing.T) {
	s, _, alice, id := heldWallet(t, time.Hour)
	ctx := context.Background()
	today := time.Now().UTC().Truncate(24 * time.Hour)
	yesterday := today.AddDate(0, 0, -1)
	if _, err := s.CommitHold(ctx, saga(alice), id); err != nil {
		t.Fatal(err)
	}
	_, tx, err := s.Capture(ctx, saga(alice), id, "rail", yesterday)
	if err != nil {
		t.Fatal(err)
	}
	if !tx.ValueDate.Equal(yesterday) || tx.OccurredAt.Before(today) {
		t.Fatalf("value date %s, occurred %s; want yesterday's date on an entry written now", tx.ValueDate, tx.OccurredAt)
	}
	other := hold(t, s, alice, 7, time.Hour)
	if _, _, err := s.Capture(ctx, saga(alice), other, "rail", time.Time{}); err != nil {
		t.Fatal(err)
	}
	for _, day := range []struct {
		from time.Time
		want int64
	}{{yesterday, 100}, {today, 7}} {
		got, err := s.RailNetBetween(ctx, day.from, day.from.AddDate(0, 0, 1), "NGN")
		if err != nil || got != day.want {
			t.Errorf("rail net for %s = %d, %v; want %d", day.from.Format("2006-01-02"), got, err, day.want)
		}
	}
}

func TestHTTPCommitAndCaptureDate(t *testing.T) {
	srv, store, _ := setupHTTP(t)
	alice := openAccount(t, store, ledger.AccountWallet, strPtr("user-alice"))
	fund(t, store, mustSystemAccount(t, store, ledger.AccountSettlement), alice, 1_000)
	id := hold(t, store, alice, 100, time.Hour)
	post := func(path, body string) (int, []byte) {
		status, _, raw := callAs(t, srv, http.MethodPost, path, body, trSigner, transferFor("user-alice"))
		return status, raw
	}

	if status, raw := post("/holds/"+id+"/commit", ""); status != http.StatusOK || !strings.Contains(string(raw), `"committed_at"`) {
		t.Fatalf("commit = %d: %s", status, raw)
	}
	tomorrow := time.Now().UTC().AddDate(0, 0, 1).Format(time.DateOnly)
	for _, body := range []string{
		`{"destination":"rail","value_date":"` + tomorrow + `"}`,
		`{"destination":"rail","value_date":"yesterday"}`,
		`{"destination":"rail","value_date":7}`,
	} {
		if status, raw := post("/holds/"+id+"/capture", body); status != http.StatusBadRequest && status != http.StatusUnprocessableEntity {
			t.Errorf("capture with %s = %d: %s", body, status, raw)
		}
	}
	if b, _ := store.Balance(context.Background(), alice.ID); b != 1_000 {
		t.Fatalf("balance = %d after refused captures, want 1000", b)
	}
	today := time.Now().UTC().Format(time.DateOnly)
	if status, raw := post("/holds/"+id+"/capture", `{"destination":"rail","value_date":"`+today+`"}`); status != http.StatusOK {
		t.Fatalf("capture = %d: %s", status, raw)
	}
}
