package wallet

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/oklog/ulid/v2"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/donaina/echo/internal/ledger"
	"github.com/donaina/echo/internal/wallet/posting"
	"github.com/donaina/echo/internal/wallet/walletdb"
)

var (
	postingAttempts = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "echo_posting_attempts_total",
		Help: "Core posting attempts, by outcome.",
	}, []string{"outcome"})

	postingOldest = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "echo_posting_oldest_seconds",
		Help: "Age of the oldest posting in each status that still waits for the core.",
	}, []string{"status"})
)

// A counter that first appears at one has not increased, so the alert on
// refusals would miss the first since a restart. It starts at zero instead.
func init() { postingAttempts.WithLabelValues("rejected") }

// ReportPostings measures how long the oldest unanswered postings have waited.
// On error the gauges keep their last values.
func (s *Store) ReportPostings(ctx context.Context) error {
	rows, err := s.q.OldestOpenPostings(ctx)
	if err != nil {
		return err
	}
	oldest := map[string]int64{"pending": 0, "unknown": 0, "blocked": 0}
	for _, r := range rows {
		oldest[r.Status] = r.OldestSeconds
	}
	for status, seconds := range oldest {
		postingOldest.WithLabelValues(status).Set(float64(seconds)) // float: not money
	}
	return nil
}

// postingDelay is how long a posting waits before the core is asked again:
// seconds, doubling with each attempt up to an hour.
func postingDelay(attempts int32) time.Duration {
	d := time.Duration(1<<min(attempts, 11)) * time.Second
	if d > time.Hour {
		d = time.Hour
	}
	return d/2 + rand.N(d/2+1)
}

// enqueuePosting writes the posting for a movement in the same transaction as
// the entries: a posted transaction always has one, or a blocked row saying
// why it cannot have one (S7). reverses is the reference of the posting this
// one undoes, or empty.
//
// The core is given the day the entries were written, not the ledger's value
// date: a transfer captured late belongs to an earlier rail session, and the
// core may have closed that day.
func enqueuePosting(ctx context.Context, q *walletdb.Queries, tx ledger.Transaction, account ledger.Account, amount int64, reverses string) error {
	now := tx.OccurredAt.UTC()
	reference := fmt.Sprintf("ECHO-%s-%s", now.Format("20060102"), ulid.Make().String()[20:])

	mapping, err := q.GetAccountMapping(ctx, account.ID)
	status, coreRef, lastError, delay := "pending", "", "", int64(0)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		// Fails closed: the operation is booked in the payment's ledger and
		// waits here until onboarding gives the account a core reference.
		status, lastError, delay = "blocked", "no core account mapping for "+account.ID, 3600
	case err != nil:
		return err
	default:
		coreRef = mapping.CoreAccountRef
	}

	operationType := string(tx.OperationType)
	_, err = q.CreatePosting(ctx, walletdb.CreatePostingParams{
		ID:              ulid.Make().String(),
		TransactionID:   tx.ID,
		TenantID:        tx.TenantID,
		OperationType:   operationType,
		AccountID:       account.ID,
		CoreAccountRef:  coreRef,
		AmountMinor:     amount,
		Currency:        account.Currency,
		ValueDate:       pgtype.Date{Time: now, Valid: true},
		ReferenceNumber: reference,
		Status:          status,
		DelaySeconds:    delay,
		LastError:       nullable(lastError),

		ReversesReference: nullable(reverses),
	})
	return err
}

// enqueueReversal posts the reversal of a transaction the core was told about.
// One it never heard of, such as an internal transfer, has nothing to undo.
func enqueueReversal(ctx context.Context, q *walletdb.Queries, reversal ledger.Transaction, originalID string) error {
	original, err := q.PostingByTransaction(ctx, originalID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if original.Status == "canceled" {
		return nil // the core never booked it
	}
	account, err := q.GetAccount(ctx, original.AccountID)
	if err != nil {
		return err
	}
	return enqueuePosting(ctx, q, reversal, accountFromRow(account), original.AmountMinor, original.ReferenceNumber)
}

// PostingWorker sends due postings to the core, asks about the ones it could
// not answer, and stops retrying what the core refused.
type PostingWorker struct {
	store  *Store
	poster posting.Poster
	logger *slog.Logger

	BatchSize int32
	Poll      time.Duration
	// Lease is how long a claim keeps other wallets away from a posting. A
	// worker sends only during the first half, so that its last call ends
	// well before another may start.
	Lease time.Duration
}

// NewPostingWorker returns a worker over store and poster.
func NewPostingWorker(store *Store, poster posting.Poster, logger *slog.Logger) *PostingWorker {
	return &PostingWorker{store: store, poster: poster, logger: logger,
		BatchSize: 20, Poll: 2 * time.Second, Lease: 5 * time.Minute}
}

// Run posts until ctx is canceled.
func (w *PostingWorker) Run(ctx context.Context) {
	ticker := time.NewTicker(w.Poll)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if _, err := w.Once(ctx); err != nil && ctx.Err() == nil {
				w.logger.Warn("posting worker", "err", err)
			}
		}
	}
}

// Once processes one batch.
func (w *PostingWorker) Once(ctx context.Context) (int, error) {
	claimed := time.Now()
	due, err := w.store.q.DuePostings(ctx, walletdb.DuePostingsParams{
		LeaseSeconds: int64(w.Lease.Seconds()), Batch: w.BatchSize,
	})
	if err != nil {
		return 0, fmt.Errorf("wallet: claim postings: %w", err)
	}
	for i, p := range due {
		if time.Since(claimed) > w.Lease/2 {
			return i, nil // the core is slow: the rest are due again when the lease ends
		}
		w.post(ctx, p)
	}
	return len(due), nil
}

func (w *PostingWorker) post(ctx context.Context, p walletdb.Posting) {
	log := w.logger.With("posting", p.ID, "reference", p.ReferenceNumber)

	mapping, err := w.store.q.GetAccountMapping(ctx, p.AccountID)
	if errors.Is(err, pgx.ErrNoRows) {
		_ = w.store.q.MarkBlocked(ctx, walletdb.MarkBlockedParams{
			ID: p.ID, LastError: nullable("no core account mapping"),
			Column3: 3600,
		})
		postingAttempts.WithLabelValues("blocked").Inc()
		log.WarnContext(ctx, "posting blocked: account has no core mapping")
		return
	}
	if err != nil {
		log.ErrorContext(ctx, "read mapping", "err", err)
		return
	}

	legs, undoes := split(p.OperationType, p.AmountMinor), ""
	if p.ReversesReference != nil {
		original, ready := w.reversible(ctx, log, p)
		if !ready {
			return
		}
		legs, undoes = opposite(split(original.OperationType, p.AmountMinor)), original.ReferenceNumber
	}

	var result posting.Result
	if p.Status == "unknown" {
		// Re-posting an unknown operation is exactly what idempotency keys
		// exist to make safe — but enquiry is cheaper and tells the truth.
		result, err = w.poster.Enquire(ctx, p.ReferenceNumber)
	} else {
		result, err = w.poster.Post(ctx, posting.Operation{
			OperationID:     p.ID,
			IdempotencyKey:  p.ReferenceNumber,
			OperationType:   p.OperationType,
			AccountRef:      p.AccountID,
			CoreAccountRef:  mapping.CoreAccountRef,
			AmountMinor:     p.AmountMinor,
			Currency:        p.Currency,
			ValueDate:       p.ValueDate.Time.Format("2006-01-02"),
			ReferenceNumber: p.ReferenceNumber,
			Narration:       narration(p.OperationType),
			Entries:         legs,

			ReversesReference: undoes,
		})
	}
	if err != nil {
		w.retry(ctx, log, p, err.Error())
		return
	}

	switch result.Status {
	case posting.Posted:
		status := "posted"
		if p.Status == "unknown" {
			status = "resolved-posted"
		}
		if err := w.store.q.MarkResolved(ctx, walletdb.MarkResolvedParams{
			ID: p.ID, NewStatus: status, CoreRef: result.CoreRef,
		}); err != nil {
			log.ErrorContext(ctx, "record posted", "err", err)
		}
		postingAttempts.WithLabelValues("posted").Inc()
		log.InfoContext(ctx, "core booked the operation", "core_ref", result.CoreRef)
	case posting.Rejected:
		status := "rejected"
		if p.Status == "unknown" {
			status = "resolved-rejected"
		}
		postingAttempts.WithLabelValues("rejected").Inc()
		// Critical: the ledger has money the core refused. Freeze the account
		// with the answer, so that neither is recorded without the other;
		// reconciliation will open the break against this reference.
		err := pgx.BeginFunc(ctx, w.store.pool, func(db pgx.Tx) error {
			q := w.store.q.WithTx(db)
			n, err := q.MarkRejected(ctx, walletdb.MarkRejectedParams{
				ID: p.ID, NewStatus: status, CoreRef: nullable(result.CoreRef),
				LastError: nullable(result.Code + ": " + result.Detail),
			})
			if err != nil || n == 0 {
				return err
			}
			return q.FreezeAccount(ctx, p.AccountID)
		})
		if err != nil {
			log.ErrorContext(ctx, "record rejection and freeze the account", "err", err)
			return
		}
		log.ErrorContext(ctx, "core rejected the operation; account frozen",
			"code", result.Code, "detail", result.Detail)
	default:
		delay := postingDelay(p.Attempts)
		if err := w.store.q.MarkUnknown(ctx, walletdb.MarkUnknownParams{
			ID: p.ID, LastError: nullable(result.Detail), Column3: int64(delay.Seconds()),
		}); err != nil {
			log.ErrorContext(ctx, "record unknown", "err", err)
		}
		postingAttempts.WithLabelValues("unknown").Inc()
		log.WarnContext(ctx, "core outcome unknown; will enquire", "in", delay)
	}
}

// reversible reports whether a reversal may be sent now. The core can only undo
// what it booked: a reversal waits for the original's answer, and is canceled
// when that answer was a refusal.
func (w *PostingWorker) reversible(ctx context.Context, log *slog.Logger, p walletdb.Posting) (walletdb.Posting, bool) {
	original, err := w.store.q.PostingByReference(ctx, *p.ReversesReference)
	if err != nil {
		log.ErrorContext(ctx, "read the reversed posting", "err", err)
		return original, false
	}
	switch original.Status {
	case "posted", "resolved-posted":
		return original, true
	case "rejected", "resolved-rejected":
		if err := w.store.q.MarkResolved(ctx, walletdb.MarkResolvedParams{ID: p.ID, NewStatus: "canceled"}); err != nil {
			log.ErrorContext(ctx, "cancel reversal", "err", err)
		}
		postingAttempts.WithLabelValues("canceled").Inc()
		log.InfoContext(ctx, "reversal canceled: the core never booked the original")
	default:
		w.retry(ctx, log, p, "waiting for the core to answer the reversed posting")
	}
	return original, false
}

func (w *PostingWorker) retry(ctx context.Context, log *slog.Logger, p walletdb.Posting, cause string) {
	delay := postingDelay(p.Attempts)
	if err := w.store.q.RetryPosting(ctx, walletdb.RetryPostingParams{
		ID: p.ID, LastError: nullable(cause), Column3: int64(delay.Seconds()),
	}); err != nil {
		log.ErrorContext(ctx, "schedule retry", "err", err)
	}
	postingAttempts.WithLabelValues("retry").Inc()
	log.WarnContext(ctx, "posting failed, retrying", "in", delay, "err", cause)
}

// split is the business split of a movement: the roles the money moved
// between, which the core maps to its own chart of accounts.
func split(operationType string, amount int64) []posting.Leg {
	switch operationType {
	case string(ledger.FundWallet):
		return []posting.Leg{
			{Role: "customer", Direction: "credit", AmountMinor: amount},
			{Role: "funding-source", Direction: "debit", AmountMinor: amount},
		}
	case string(ledger.WithdrawWallet):
		return []posting.Leg{
			{Role: "customer", Direction: "debit", AmountMinor: amount},
			{Role: "destination", Direction: "credit", AmountMinor: amount},
		}
	}
	return nil
}

func opposite(legs []posting.Leg) []posting.Leg {
	for i := range legs {
		if legs[i].Direction == "debit" {
			legs[i].Direction = "credit"
		} else {
			legs[i].Direction = "debit"
		}
	}
	return legs
}

func narration(operationType string) string {
	switch operationType {
	case string(ledger.FundWallet):
		return "Wallet funding"
	case string(ledger.WithdrawWallet):
		return "Wallet withdrawal"
	case string(ledger.Reversal):
		return "Reversal"
	}
	return operationType
}

func nullable(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// UpsertMapping records the core account an account posts against.
func (s *Store) UpsertMapping(ctx context.Context, accountID, coreRef, product string) (walletdb.AccountMapping, error) {
	row, err := s.q.UpsertAccountMapping(ctx, walletdb.UpsertAccountMappingParams{
		PaymentsAccountID: accountID,
		CoreAccountRef:    coreRef,
		CoreProduct:       product,
	})
	if err != nil {
		return walletdb.AccountMapping{}, mapError(err)
	}
	return row, nil
}

// PostingRow is the shape reconciliation reads.
type PostingRow struct {
	ID              string
	ReferenceNumber string
	TransactionID   string
	OperationType   string
	AccountID       string
	AmountMinor     int64
	Currency        string
	ValueDate       time.Time
	Status          string
	CoreRef         *string
}

// PostingsBetween returns postings by value date and currency.
func (s *Store) PostingsBetween(ctx context.Context, from, to time.Time, currency string) ([]PostingRow, error) {
	rows, err := s.q.PostingsBetween(ctx, walletdb.PostingsBetweenParams{
		FromDate: pgtype.Date{Time: from, Valid: true},
		ToDate:   pgtype.Date{Time: to, Valid: true},
		Currency: currency,
	})
	if err != nil {
		return nil, mapError(err)
	}
	out := make([]PostingRow, 0, len(rows))
	for _, p := range rows {
		out = append(out, PostingRow{
			ID: p.ID, ReferenceNumber: p.ReferenceNumber, TransactionID: p.TransactionID,
			OperationType: p.OperationType, AccountID: p.AccountID,
			AmountMinor: p.AmountMinor, Currency: p.Currency,
			ValueDate: p.ValueDate.Time, Status: p.Status, CoreRef: p.CoreRef,
		})
	}
	return out, nil
}

// RailNetBetween is the rail account's net movement for the business dates from
// from up to, not including, to: the ledger side of what the switch settles. It
// goes by value date, because a movement applied before midnight can be booked
// after it.
func (s *Store) RailNetBetween(ctx context.Context, from, to time.Time, currency string) (int64, error) {
	row, err := s.q.RailNetBetween(ctx, walletdb.RailNetBetweenParams{
		Currency: currency,
		FromTime: pgtype.Timestamptz{Time: from.AddDate(0, 0, -1), Valid: true},
		FromDate: pgtype.Date{Time: from, Valid: true},
		ToDate:   pgtype.Date{Time: to, Valid: true},
	})
	if err != nil {
		return 0, mapError(err)
	}
	return row.Total, nil
}
