package wallet

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/donaina/echo/internal/ledger"
	apperr "github.com/donaina/echo/internal/platform/errors"
	"github.com/donaina/echo/internal/platform/idempotency"
	"github.com/donaina/echo/internal/wallet/walletdb"
)

// lockAttempts bounds the serialization retries. A retry is cheap; an
// unbounded retry is a retry storm.
const lockAttempts = 3

// Fund credits a wallet from the core's settlement account. A credit needs no
// sufficiency check, but it still takes the account lock so that a frozen or
// closed account is refused at the same point as a debit.
func (s *Store) Fund(ctx context.Context, actor Actor, walletID string, amount ledger.AmountMinor, currency, sourceRef, reference, correlationID string) (ledger.Transaction, error) {
	return s.fundFrom(ctx, actor, NeedFund, ledger.AccountSettlement, walletID, amount, currency, sourceRef, reference, correlationID, time.Time{})
}

// CreditFromRail credits a wallet from the rail's settlement position: money
// that arrived through the switch. An instruction is credited once, ever: a
// second delivery gets the original transaction back and moves nothing, and
// the same instruction id for a different amount or currency is a conflict.
// valueDate is the business date the switch settles it on; zero means today.
func (s *Store) CreditFromRail(ctx context.Context, actor Actor, walletID string, amount ledger.AmountMinor, currency, instruction, reference, correlationID string, valueDate time.Time) (ledger.Transaction, error) {
	if instruction == "" {
		return ledger.Transaction{}, apperr.New(apperr.ValidationFailed, "a rail credit needs its instruction id")
	}
	if tx, found, err := s.bookedRailCredit(ctx, instruction, amount, currency); found || err != nil {
		return tx, err
	}
	tx, err := s.fundFrom(ctx, actor, NeedRailCredit, ledger.AccountRail, walletID, amount, currency, instruction, reference, correlationID, valueDate,
		func(ctx context.Context, q *walletdb.Queries, tx ledger.Transaction) error {
			n, err := q.RecordRailCredit(ctx, walletdb.RecordRailCreditParams{
				InstructionID: instruction, TransactionID: tx.ID,
				AmountMinor: int64(amount), Currency: currency,
			})
			if err != nil {
				return err
			}
			if n == 0 {
				return errRailCreditBooked
			}
			return nil
		})
	if errors.Is(err, errRailCreditBooked) {
		// A concurrent delivery booked it first; this one rolled back.
		tx, _, err = s.bookedRailCredit(ctx, instruction, amount, currency)
	}
	return tx, err
}

var errRailCreditBooked = errors.New("wallet: rail instruction already credited")

// bookedRailCredit returns the credit already booked for an instruction.
func (s *Store) bookedRailCredit(ctx context.Context, instruction string, amount ledger.AmountMinor, currency string) (ledger.Transaction, bool, error) {
	booked, err := s.q.GetRailCredit(ctx, instruction)
	if errors.Is(err, pgx.ErrNoRows) {
		return ledger.Transaction{}, false, nil
	}
	if err != nil {
		return ledger.Transaction{}, false, err
	}
	if booked.AmountMinor != int64(amount) || booked.Currency != currency {
		return ledger.Transaction{}, true, apperr.New(apperr.Conflict,
			"this rail instruction was already credited for a different payment")
	}
	row, err := s.q.GetTransaction(ctx, booked.TransactionID)
	if err != nil {
		return ledger.Transaction{}, true, err
	}
	entries, err := s.q.GetTransactionEntries(ctx, booked.TransactionID)
	if err != nil {
		return ledger.Transaction{}, true, err
	}
	return transactionFromRow(row, entries), true, nil
}

// fundFrom credits walletID from one of the platform's system accounts. Each
// of within runs in the money transaction, after the entries are written.
func (s *Store) fundFrom(ctx context.Context, actor Actor, need Need, sourceType ledger.AccountType, walletID string, amount ledger.AmountMinor, currency, sourceRef, reference, correlationID string, valueDate time.Time,
	within ...func(context.Context, *walletdb.Queries, ledger.Transaction) error) (ledger.Transaction, error) {
	w, err := s.Account(ctx, walletID)
	if err != nil {
		return ledger.Transaction{}, err
	}
	if currency != w.Currency {
		return ledger.Transaction{}, mismatch(currency, w.Currency)
	}
	settlement, err := s.SystemAccount(ctx, w.TenantID, sourceType, w.Currency)
	if err != nil {
		return ledger.Transaction{}, apperr.New(apperr.CurrencyMismatch,
			fmt.Sprintf("%s is not a supported currency", currency))
	}

	facts := newTransaction(w.TenantID, ledger.FundWallet, reference, actor.CreatedBy(), correlationID)
	if !valueDate.IsZero() {
		facts.ValueDate = valueDate
	}

	var out ledger.Transaction
	err = s.withAccountLocks(ctx, []string{w.ID, settlement.ID}, func(ctx context.Context, q *walletdb.Queries, locked map[string]ledger.Account) error {
		walletAcc := locked[w.ID]
		source := locked[settlement.ID]
		if err := Authorize(actor, walletAcc, need); err != nil {
			return err
		}
		if err := creditable(walletAcc); err != nil {
			return err
		}
		if err := debitable(source); err != nil {
			return err
		}
		tx, err := ledger.Build([]ledger.Leg{
			{AccountID: source.ID, DeltaMinor: -amount, Currency: source.Currency},
			{AccountID: walletAcc.ID, DeltaMinor: amount, Currency: walletAcc.Currency},
		}, facts)
		if err != nil {
			return err
		}
		if sourceRef != "" {
			tx.Metadata = metadataFor("source_ref", sourceRef)
		}
		if err := postWith(ctx, q, tx); err != nil {
			return err
		}
		if err := enqueuePosting(ctx, q, tx, walletAcc, int64(amount), ""); err != nil {
			return err
		}
		for _, f := range within {
			if err := f(ctx, q, tx); err != nil {
				return err
			}
		}
		out = tx
		return nil
	})
	if err != nil {
		return ledger.Transaction{}, err
	}
	return out, nil
}

// Withdraw debits a wallet into the settlement account, but only when the
// derived balance covers it at the moment of the write.
func (s *Store) Withdraw(ctx context.Context, actor Actor, walletID string, amount ledger.AmountMinor, currency, destinationRef, reference, correlationID string) (ledger.Transaction, error) {
	w, err := s.Account(ctx, walletID)
	if err != nil {
		return ledger.Transaction{}, err
	}
	if currency != w.Currency {
		return ledger.Transaction{}, mismatch(currency, w.Currency)
	}
	destination, err := s.SystemAccount(ctx, w.TenantID, ledger.AccountSettlement, w.Currency)
	if err != nil {
		return ledger.Transaction{}, apperr.New(apperr.CurrencyMismatch,
			fmt.Sprintf("%s is not a supported currency", currency))
	}

	var out ledger.Transaction
	err = s.withAccountLocks(ctx, []string{w.ID, destination.ID}, func(ctx context.Context, q *walletdb.Queries, locked map[string]ledger.Account) error {
		source := locked[w.ID]
		dest := locked[destination.ID]
		if err := Authorize(actor, source, NeedWithdraw); err != nil {
			return err
		}
		if err := debitable(source); err != nil {
			return err
		}
		if err := creditable(dest); err != nil {
			return err
		}
		available, err := availableIn(ctx, q, source.ID)
		if err != nil {
			return err
		}
		if available < int64(amount) {
			return insufficient(available, amount, source.Currency)
		}
		tx, err := ledger.Build([]ledger.Leg{
			{AccountID: source.ID, DeltaMinor: -amount, Currency: source.Currency},
			{AccountID: dest.ID, DeltaMinor: amount, Currency: dest.Currency},
		}, newTransaction(w.TenantID, ledger.WithdrawWallet, reference, actor.CreatedBy(), correlationID))
		if err != nil {
			return err
		}
		if destinationRef != "" {
			tx.Metadata = metadataFor("destination_ref", destinationRef)
		}
		if err := postWith(ctx, q, tx); err != nil {
			return err
		}
		if err := enqueuePosting(ctx, q, tx, source, int64(amount), ""); err != nil {
			return err
		}
		out = tx
		return nil
	})
	if err != nil {
		return ledger.Transaction{}, err
	}
	return out, nil
}

// InternalTransfer moves money between two wallets in one database
// transaction. Both legs are written together, so there is nothing to
// compensate and no hold is needed.
func (s *Store) InternalTransfer(ctx context.Context, actor Actor, fromID, toID string, amount ledger.AmountMinor, currency, reference, correlationID string) (ledger.Transaction, error) {
	if fromID == toID {
		return ledger.Transaction{}, apperr.New(apperr.SelfTransfer, "from_account and to_account must differ")
	}
	from, err := s.Account(ctx, fromID)
	if err != nil {
		return ledger.Transaction{}, err
	}
	to, err := s.Account(ctx, toID)
	if err != nil {
		return ledger.Transaction{}, err
	}
	if from.Currency != to.Currency {
		return ledger.Transaction{}, mismatch(from.Currency, to.Currency)
	}
	if currency != from.Currency {
		return ledger.Transaction{}, mismatch(currency, from.Currency)
	}

	var out ledger.Transaction
	err = s.withAccountLocks(ctx, []string{from.ID, to.ID}, func(ctx context.Context, q *walletdb.Queries, locked map[string]ledger.Account) error {
		source := locked[from.ID]
		dest := locked[to.ID]
		if err := Authorize(actor, source, NeedTransfer); err != nil {
			return err
		}
		if err := debitable(source); err != nil {
			return err
		}
		if err := creditable(dest); err != nil {
			return err
		}
		available, err := availableIn(ctx, q, source.ID)
		if err != nil {
			return err
		}
		if available < int64(amount) {
			return insufficient(available, amount, source.Currency)
		}
		tx, err := ledger.Build([]ledger.Leg{
			{AccountID: source.ID, DeltaMinor: -amount, Currency: source.Currency},
			{AccountID: dest.ID, DeltaMinor: amount, Currency: dest.Currency},
		}, newTransaction(from.TenantID, ledger.InternalTransfer, reference, actor.CreatedBy(), correlationID))
		if err != nil {
			return err
		}
		if err := postWith(ctx, q, tx); err != nil {
			return err
		}
		out = tx
		return nil
	})
	if err != nil {
		return ledger.Transaction{}, err
	}
	return out, nil
}

// withAccountLocks is the only way to write a movement that depends on a
// balance. It locks every account in ascending ID order — which is what stops
// two opposite transfers from deadlocking — and computes inside the lock.
//
// The lock is the guarantee, not the isolation level; Article VIII permits
// either. Under SERIALIZABLE every waiter's snapshot is already stale when it
// acquires the lock, so two hundred concurrent withdrawals abort and retry in
// a storm. Under READ COMMITTED the balance read after the lock sees every
// committed predecessor, and the lock keeps successors out. Reversals take the
// same account locks, so no entry writer bypasses the protocol.
func (s *Store) withAccountLocks(
	ctx context.Context,
	ids []string,
	fn func(context.Context, *walletdb.Queries, map[string]ledger.Account) error,
) error {
	order := slices.Clone(ids)
	slices.Sort(order)
	order = slices.Compact(order)

	var last error
	for attempt := 0; attempt < lockAttempts; attempt++ {
		if attempt > 0 {
			wait := time.Duration(attempt)*10*time.Millisecond + time.Duration(rand.IntN(10))*time.Millisecond
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(wait):
			}
		}
		err := pgx.BeginTxFunc(ctx, s.pool, pgx.TxOptions{}, func(db pgx.Tx) error {
			q := s.q.WithTx(db)
			accounts := make(map[string]ledger.Account, len(order))
			for _, id := range order {
				row, err := q.LockAccount(ctx, id)
				if errors.Is(err, pgx.ErrNoRows) {
					return apperr.New(apperr.AccountNotFound, "no account with that id")
				}
				if err != nil {
					return err
				}
				accounts[id] = accountFromRow(row)
			}
			return fn(ctx, q, accounts)
		})
		if err == nil {
			return nil
		}
		last = err
		if !retryable(err) {
			return mapError(err)
		}
	}
	return mapError(last)
}

// postWith writes a transaction and its entries. The caller holds the lock of
// every account the entries touch.
func postWith(ctx context.Context, q *walletdb.Queries, t ledger.Transaction) error {
	if err := orderEntries(ctx, q, t.Entries); err != nil {
		return err
	}
	if _, err := q.CreateTransaction(ctx, transactionParams(t)); err != nil {
		return err
	}
	for _, e := range t.Entries {
		if _, err := q.CreateEntry(ctx, entryParams(e)); err != nil {
			return err
		}
	}
	return bindKey(ctx, q, t.ID)
}

// orderEntries stamps entries strictly after the latest entry of every account
// they touch. A checkpoint covers everything up to its boundary, so an entry
// stamped before one would never be counted. The clock alone cannot promise
// the order: a writer may read it before it waits for a lock, and two
// processes disagree about the time. The account locks make the latest entry
// final while this looks.
func orderEntries(ctx context.Context, q *walletdb.Queries, entries []ledger.Entry) error {
	if len(entries) == 0 {
		return nil
	}
	// The database keeps microseconds; compare in what it will store.
	at := entries[0].CreatedAt.Truncate(time.Microsecond)
	seen := make(map[string]bool, len(entries))
	for _, e := range entries {
		if seen[e.AccountID] {
			continue
		}
		seen[e.AccountID] = true
		tip, err := q.LatestEntry(ctx, e.AccountID)
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		if !at.After(tip.CreatedAt.Time) {
			at = tip.CreatedAt.Time.Add(time.Microsecond).UTC()
		}
	}
	for i := range entries {
		entries[i].CreatedAt = at
	}
	return nil
}

// bindKey commits the request's idempotency key with what it created.
func bindKey(ctx context.Context, q *walletdb.Queries, resourceID string) error {
	return idempotency.Bind(ctx, resourceID, func(ctx context.Context, id, resource string) (int64, error) {
		return q.BindIdempotencyKey(ctx, walletdb.BindIdempotencyKeyParams{ID: id, ResourceID: resource})
	})
}

func newTransaction(tenant string, op ledger.OperationType, reference, by, correlationID string) ledger.NewTransaction {
	now := time.Now().UTC()
	return ledger.NewTransaction{
		TenantID:      tenant,
		OperationType: op,
		OccurredAt:    now,
		ValueDate:     now,
		CorrelationID: correlationID,
		CreatedBy:     by,
		Reference:     reference,
	}
}

func debitable(a ledger.Account) error {
	switch a.Status {
	case ledger.StatusActive:
		return nil
	case ledger.StatusFrozen:
		return apperr.New(apperr.AccountFrozen, "account is frozen")
	default:
		return apperr.New(apperr.AccountClosed, "account is closed")
	}
}

// creditable follows the ledger model: a frozen account can still receive
// money; a closed one cannot.
func creditable(a ledger.Account) error {
	if a.Status == ledger.StatusClosed {
		return apperr.New(apperr.AccountClosed, "account is closed")
	}
	return nil
}

func mismatch(got, want string) error {
	return apperr.New(apperr.CurrencyMismatch,
		fmt.Sprintf("currency %s does not match the account's %s", got, want)).
		WithMeta("currency", want)
}

func insufficient(balance int64, amount ledger.AmountMinor, currency string) error {
	return apperr.New(apperr.InsufficientFunds,
		fmt.Sprintf("available balance %d is less than the requested %d", balance, amount)).
		WithMeta("available_minor", balance).
		WithMeta("requested_minor", int64(amount)).
		WithMeta("currency", currency)
}

func metadataFor(key, value string) json.RawMessage {
	b, _ := json.Marshal(map[string]string{key: value})
	return b
}

func retryable(err error) bool {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return false
	}
	return pgErr.Code == "40001" || pgErr.Code == "40P01"
}
