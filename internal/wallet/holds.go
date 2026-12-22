package wallet

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/donaina/echo/internal/ledger"
	apperr "github.com/donaina/echo/internal/platform/errors"
	"github.com/donaina/echo/internal/wallet/walletdb"
)

// PlaceHold reserves amount from an account. It changes available balance and
// produces no entries; only a capture moves money. Calling it again with the
// same id and terms is a no-op, which is what makes the saga's retry safe.
func (s *Store) PlaceHold(ctx context.Context, actor Actor, holdID, accountID string, amount ledger.AmountMinor, currency, reference string, ttl time.Duration) (ledger.Hold, error) {
	expiresAt := time.Now().UTC().Add(ttl)
	var out ledger.Hold

	err := s.withAccountLocks(ctx, []string{accountID}, func(ctx context.Context, q *walletdb.Queries, locked map[string]ledger.Account) error {
		acc := locked[accountID]
		if err := Authorize(actor, acc, NeedInternal); err != nil {
			return err
		}
		if acc.Currency != currency {
			return mismatch(currency, acc.Currency)
		}
		if err := debitable(acc); err != nil {
			return err
		}

		existing, err := q.GetHold(ctx, holdID)
		if err == nil {
			if existing.AccountID != accountID || existing.AmountMinor != int64(amount) {
				return apperr.New(apperr.Conflict, "hold id already used with different terms")
			}
			out = holdFromRow(existing)
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}

		available, err := availableIn(ctx, q, accountID)
		if err != nil {
			return err
		}
		if available < int64(amount) {
			return insufficient(available, amount, currency)
		}

		row, err := q.CreateHold(ctx, walletdb.CreateHoldParams{
			ID:          holdID,
			TenantID:    acc.TenantID,
			AccountID:   accountID,
			AmountMinor: int64(amount),
			Currency:    currency,
			Reference:   reference,
			CreatedBy:   actor.CreatedBy(),
			ExpiresAt:   pgtype.Timestamptz{Time: expiresAt, Valid: true},
		})
		if err != nil {
			return err
		}
		out = holdFromRow(row)
		return nil
	})
	if err != nil {
		return ledger.Hold{}, err
	}
	return out, nil
}

// CommitHold stops a hold expiring, because its transfer is about to be sent.
// It is the last point at which the account can refuse: afterwards the switch
// may have paid, and Capture records that whatever the account's status.
//
// Committing twice returns the first commit. A hold already captured is
// returned as it is, since its money is already secured. One that expired or was
// released is a conflict, and the transfer must not be sent.
func (s *Store) CommitHold(ctx context.Context, actor Actor, holdID string) (ledger.Hold, error) {
	row, err := s.q.GetHold(ctx, holdID)
	if errors.Is(err, pgx.ErrNoRows) {
		return ledger.Hold{}, apperr.New(apperr.Conflict, "no hold with that id")
	}
	if err != nil {
		return ledger.Hold{}, mapError(err)
	}

	var out ledger.Hold
	err = s.withAccountLocks(ctx, []string{row.AccountID}, func(ctx context.Context, q *walletdb.Queries, locked map[string]ledger.Account) error {
		if err := Authorize(actor, locked[row.AccountID], NeedInternal); err != nil {
			return err
		}
		// The sweeper takes no account lock, so the hold's own row lock is
		// what decides between a commit and an expiry.
		held, err := q.LockHold(ctx, holdID)
		if err != nil {
			return err
		}
		h := holdFromRow(held)
		if h.Kind == "review" {
			return apperr.New(apperr.Conflict, "a review hold cannot be committed")
		}
		if h.Status == ledger.HoldCaptured || h.Status == ledger.HoldOpen && h.CommittedAt != nil {
			out = h
			return nil
		}
		if h.Status != ledger.HoldOpen {
			return apperr.New(apperr.Conflict, fmt.Sprintf("hold is %s, not open", h.Status))
		}
		if err := debitable(locked[row.AccountID]); err != nil {
			return err
		}
		committed, err := q.CommitHold(ctx, holdID)
		if err != nil {
			return err
		}
		out = holdFromRow(committed)
		return nil
	})
	if err != nil {
		return ledger.Hold{}, err
	}
	return out, nil
}

// Capture turns a hold into money movement: one balanced transaction from the
// held account into settlement. Capturing an already captured hold returns the
// original transaction, so the saga can retry it. The money leaves the
// platform, so the core is told in the same transaction.
//
// valueDate is the business date the movement settles on; zero means today.
func (s *Store) Capture(ctx context.Context, actor Actor, holdID, destinationType string, valueDate time.Time) (ledger.Hold, ledger.Transaction, error) {
	row, err := s.q.GetHold(ctx, holdID)
	if errors.Is(err, pgx.ErrNoRows) {
		return ledger.Hold{}, ledger.Transaction{}, apperr.New(apperr.Conflict, "no hold with that id")
	}
	if err != nil {
		return ledger.Hold{}, ledger.Transaction{}, mapError(err)
	}
	hold := holdFromRow(row)

	source, err := s.Account(ctx, hold.AccountID)
	if err != nil {
		return ledger.Hold{}, ledger.Transaction{}, err
	}
	targetType := ledger.AccountSettlement
	if destinationType == string(ledger.AccountRail) {
		// An outbound rail transfer pays the switch's settlement account, not
		// the core's: the counterparty that received the money is the rail.
		targetType = ledger.AccountRail
	}
	destination, err := s.SystemAccount(ctx, source.TenantID, targetType, hold.Currency)
	if err != nil {
		return ledger.Hold{}, ledger.Transaction{}, err
	}

	var outHold ledger.Hold
	var outTx ledger.Transaction
	err = s.withAccountLocks(ctx, []string{source.ID, destination.ID}, func(ctx context.Context, q *walletdb.Queries, locked map[string]ledger.Account) error {
		held, err := q.LockHold(ctx, holdID)
		if errors.Is(err, pgx.ErrNoRows) {
			return apperr.New(apperr.Conflict, "no hold with that id")
		}
		if err != nil {
			return err
		}
		h := holdFromRow(held)

		if err := Authorize(actor, locked[source.ID], NeedInternal); err != nil {
			return err
		}

		if h.Kind == "review" {
			return apperr.New(apperr.Conflict, "a review hold cannot be captured")
		}
		switch h.Status {
		case ledger.HoldCaptured:
			if h.TransactionID == nil {
				return apperr.New(apperr.Conflict, "hold is captured without a transaction")
			}
			txRow, err := q.GetTransaction(ctx, *h.TransactionID)
			if err != nil {
				return err
			}
			entries, err := q.GetTransactionEntries(ctx, *h.TransactionID)
			if err != nil {
				return err
			}
			outHold = h
			outTx = transactionFromRow(txRow, entries)
			return nil
		case ledger.HoldOpen:
			// continue below
		default:
			return apperr.New(apperr.Conflict,
				fmt.Sprintf("hold is %s, not open", h.Status))
		}

		src := locked[source.ID]
		dst := locked[destination.ID]
		if h.CommittedAt == nil {
			if err := debitable(src); err != nil {
				return err
			}
		}
		if err := creditable(dst); err != nil {
			return err
		}
		if src.Currency != h.Currency {
			return mismatch(h.Currency, src.Currency)
		}

		now := time.Now().UTC()
		if valueDate.IsZero() {
			valueDate = now
		}
		tx, err := ledger.Build([]ledger.Leg{
			{AccountID: src.ID, DeltaMinor: -h.AmountMinor, Currency: h.Currency},
			{AccountID: dst.ID, DeltaMinor: h.AmountMinor, Currency: h.Currency},
		}, ledger.NewTransaction{
			TenantID:      h.TenantID,
			OperationType: ledger.WithdrawWallet,
			OccurredAt:    now,
			ValueDate:     valueDate,
			CorrelationID: "hold-capture-" + h.ID,
			CreatedBy:     "wallet",
			Reference:     h.Reference,
		})
		if err != nil {
			return err
		}
		if err := postWith(ctx, q, tx); err != nil {
			return err
		}
		if err := enqueuePosting(ctx, q, tx, src, int64(h.AmountMinor), ""); err != nil {
			return err
		}
		settled, err := q.SettleHold(ctx, walletdb.SettleHoldParams{
			ID: holdID, Status: string(ledger.HoldCaptured), TransactionID: &tx.ID,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return apperr.New(apperr.Conflict, "hold is no longer open")
		}
		if err != nil {
			return err
		}
		outHold = holdFromRow(settled)
		outTx = tx
		return nil
	})
	if err != nil {
		return ledger.Hold{}, ledger.Transaction{}, err
	}
	return outHold, outTx, nil
}

// Release returns a reservation without moving money. Releasing a released or
// expired hold is a no-op; releasing a captured one is a conflict.
//
// Each audit record is written in the same transaction, and only when the hold
// is released now; its subject, if empty, is the hold's account.
func (s *Store) Release(ctx context.Context, actor Actor, holdID string, audits ...auditRecord) (ledger.Hold, error) {
	var out ledger.Hold
	err := pgx.BeginFunc(ctx, s.pool, func(db pgx.Tx) error {
		q := s.q.WithTx(db)
		row, err := q.LockHold(ctx, holdID)
		if errors.Is(err, pgx.ErrNoRows) {
			return apperr.New(apperr.Conflict, "no hold with that id")
		}
		if err != nil {
			return err
		}
		h := holdFromRow(row)
		account, err := q.GetAccount(ctx, h.AccountID)
		if err != nil {
			return err
		}
		if h.Kind == "review" {
			// A review hold is the back office's: releasing it needs the
			// operator's command scope.
			if !actor.Has("command:execute") {
				return apperr.New(apperr.Forbidden, "releasing a review hold requires command:execute")
			}
		} else if err := Authorize(actor, accountFromRow(account), NeedInternal); err != nil {
			return err
		}
		switch h.Status {
		case ledger.HoldReleased, ledger.HoldExpired:
			out = h
			return nil
		case ledger.HoldCaptured:
			return apperr.New(apperr.Conflict, "hold is captured; reverse the transaction instead")
		}
		settled, err := q.SettleHold(ctx, walletdb.SettleHoldParams{
			ID: holdID, Status: string(ledger.HoldReleased),
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return apperr.New(apperr.Conflict, "hold is no longer open")
		}
		if err != nil {
			return err
		}
		out = holdFromRow(settled)
		for i := range audits {
			if audits[i].Subject == "" {
				audits[i].Subject = out.AccountID
			}
		}
		return writeAudits(ctx, q, actor, audits)
	})
	if err != nil {
		return ledger.Hold{}, mapError(err)
	}
	return out, nil
}

// ExpireHolds releases holds past their deadline. It is a safety net for a
// saga that died, not the primary path. A committed hold is never expired: its
// transfer may have been sent.
func (s *Store) ExpireHolds(ctx context.Context) (int64, error) {
	rows, err := s.q.ExpireHolds(ctx)
	if err != nil {
		return 0, mapError(err)
	}
	return int64(len(rows)), nil
}

// Available is the ledger balance minus every open hold: what can be spent.
func (s *Store) Available(ctx context.Context, accountID string) (ledger.AmountMinor, error) {
	balance, err := s.Balance(ctx, accountID)
	if err != nil {
		return 0, err
	}
	holds, err := s.q.OpenHoldTotal(ctx, accountID)
	if err != nil {
		return 0, mapError(err)
	}
	return balance - ledger.AmountMinor(holds), nil
}

func availableIn(ctx context.Context, q *walletdb.Queries, accountID string) (int64, error) {
	// The same derivation the read path uses: checkpoint plus what follows it.
	balance, err := balanceFrom(ctx, q, accountID)
	if err != nil {
		return 0, err
	}
	holds, err := q.OpenHoldTotal(ctx, accountID)
	if err != nil {
		return 0, err
	}
	return int64(balance) - holds, nil
}

func holdFromRow(h walletdb.Hold) ledger.Hold {
	var committedAt *time.Time
	if h.CommittedAt.Valid {
		committedAt = &h.CommittedAt.Time
	}
	return ledger.Hold{
		CommittedAt:   committedAt,
		ID:            h.ID,
		TenantID:      h.TenantID,
		AccountID:     h.AccountID,
		AmountMinor:   ledger.AmountMinor(h.AmountMinor),
		Currency:      h.Currency,
		Reference:     h.Reference,
		CreatedBy:     h.CreatedBy,
		Kind:          h.Kind,
		Status:        ledger.HoldStatus(h.Status),
		TransactionID: h.TransactionID,
		ExpiresAt:     h.ExpiresAt.Time,
		CreatedAt:     h.CreatedAt.Time,
		UpdatedAt:     h.UpdatedAt.Time,
	}
}
