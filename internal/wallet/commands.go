package wallet

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/oklog/ulid/v2"

	"github.com/donaina/echo/internal/ledger"
	apperr "github.com/donaina/echo/internal/platform/errors"
	"github.com/donaina/echo/internal/wallet/walletdb"
)

// The back office's commands, from Stage 9's four. A command is a promise
// about a human decision: it carries a reason, it is attributed, and it is
// idempotent by its command id (the Idempotency-Key at the transport).

// PlaceReviewHold stops money without moving it: a hold that never expires and
// that no automatic process may capture. Available balance falls by the amount
// until the back office releases it.
//
// Each audit record is written in the same transaction as the hold.
func (s *Store) PlaceReviewHold(ctx context.Context, actor Actor, holdID, accountID string, amount ledger.AmountMinor, currency, reference string, audits ...auditRecord) (ledger.Hold, error) {
	var out ledger.Hold
	err := s.withAccountLocks(ctx, []string{accountID}, func(ctx context.Context, q *walletdb.Queries, locked map[string]ledger.Account) error {
		acc := locked[accountID]
		if err := Authorize(actor, acc, NeedReviewHold); err != nil {
			return err
		}
		if acc.Currency != currency {
			return mismatch(currency, acc.Currency)
		}
		if existing, err := q.GetHold(ctx, holdID); err == nil {
			out = holdFromRow(existing)
			return nil
		}
		available, err := availableIn(ctx, q, accountID)
		if err != nil {
			return err
		}
		if available < int64(amount) {
			return insufficient(available, amount, currency)
		}
		row, err := q.CreateReviewHold(ctx, walletdb.CreateReviewHoldParams{
			ID: holdID, TenantID: acc.TenantID, AccountID: accountID,
			AmountMinor: int64(amount), Currency: currency,
			Reference: reference, CreatedBy: actor.CreatedBy(),
		})
		if err != nil {
			return err
		}
		out = holdFromRow(row)
		if err := writeAudits(ctx, q, actor, audits); err != nil {
			return err
		}
		return bindKey(ctx, q, holdID)
	})
	if err != nil {
		return ledger.Hold{}, err
	}
	return out, nil
}

// ReviewHoldCommand is the operator's instruction.
type ReviewHoldCommand struct {
	AccountID   string
	AmountMinor int64
	Currency    string
	Reference   string
	Reason      string
}

// PlaceReviewHold is the service's command entry point.
func (s *Service) PlaceReviewHold(ctx context.Context, actor Actor, cmd ReviewHoldCommand) (ledger.Hold, error) {
	accountID, err := requireID("account_id", cmd.AccountID)
	if err != nil {
		return ledger.Hold{}, err
	}
	if err := requireAmount(cmd.AmountMinor); err != nil {
		return ledger.Hold{}, err
	}
	if err := requireCurrency(cmd.Currency); err != nil {
		return ledger.Hold{}, err
	}
	if cmd.Reason == "" {
		return ledger.Hold{}, validation("reason", "a command must say why")
	}
	holdID := ulid.Make().String()
	return s.store.PlaceReviewHold(ctx, actor, holdID, accountID,
		ledger.AmountMinor(cmd.AmountMinor), cmd.Currency, cmd.Reference,
		auditRecord{Action: "transfer.placeHoldForReview", Subject: accountID, Detail: map[string]any{
			"hold_id": holdID, "amount_minor": cmd.AmountMinor, "currency": cmd.Currency,
			"reason": cmd.Reason,
		}})
}

// ReleaseReviewHold returns the money to available.
func (s *Service) ReleaseReviewHold(ctx context.Context, actor Actor, holdID, reason string) (ledger.Hold, error) {
	id, err := requireID("hold_id", holdID)
	if err != nil {
		return ledger.Hold{}, err
	}
	if reason == "" {
		return ledger.Hold{}, validation("reason", "a command must say why")
	}
	return s.store.Release(ctx, actor, id, auditRecord{
		Action: "transfer.releaseReviewHold", Detail: map[string]any{"hold_id": id, "reason": reason},
	})
}

// Statement is a generated document.
type Statement struct {
	ID        string
	AccountID string
	From      time.Time
	To        time.Time
	Status    string
	Path      string
	Totals    map[string]int64
}

// RequestStatement renders a statement for an account over a date range. It is
// generated now and delivered as a file; the asynchronous delivery channel is
// the notification service's, and the signed link follows in the pilot.
func (s *Service) RequestStatement(ctx context.Context, actor Actor, accountID string, from, to time.Time, reason string) (Statement, error) {
	if !actor.Has("command:execute") {
		return Statement{}, apperr.New(apperr.Forbidden, "a statement request requires command:execute")
	}
	id, err := requireID("account_id", accountID)
	if err != nil {
		return Statement{}, err
	}
	if reason == "" {
		return Statement{}, validation("reason", "a command must say why")
	}
	if !to.After(from) {
		return Statement{}, validation("to", "must be after from")
	}
	if _, err := s.store.Wallet(ctx, actor, id); err != nil {
		return Statement{}, err
	}

	entries, err := s.store.q.ListEntriesRange(ctx, walletdb.ListEntriesRangeParams{
		AccountID: id,
		FromTime:  pgtype.Timestamptz{Time: from, Valid: true},
		ToTime:    pgtype.Timestamptz{Time: to, Valid: true},
	})
	if err != nil {
		return Statement{}, mapError(err)
	}

	var total int64
	for _, e := range entries {
		total += e.DeltaMinor
	}
	statementID := ulid.Make().String()
	totals := map[string]int64{"net_minor": total, "entries": int64(len(entries))}

	path, err := s.store.WriteStatement(statementID, entries)
	if err != nil {
		return Statement{}, err
	}
	totalsJSON, _ := json.Marshal(totals)
	// The record and its audit row commit together. A rendered file that no
	// committed record points at is never served.
	err = pgx.BeginFunc(ctx, s.store.pool, func(db pgx.Tx) error {
		q := s.store.q.WithTx(db)
		if _, err := q.CreateStatement(ctx, walletdb.CreateStatementParams{
			ID: statementID, AccountID: id,
			FromDate: pgtype.Date{Time: from, Valid: true},
			ToDate:   pgtype.Date{Time: to, Valid: true},
		}); err != nil {
			return err
		}
		if err := q.FinishStatement(ctx, walletdb.FinishStatementParams{
			ID: statementID, Status: "ready", Path: &path, Totals: totalsJSON,
		}); err != nil {
			return err
		}
		return writeAudits(ctx, q, actor, []auditRecord{{
			Action: "statement.request", Subject: id, Detail: map[string]any{
				"statement_id": statementID, "from": from.Format("2006-01-02"),
				"to": to.Format("2006-01-02"), "reason": reason,
			},
		}})
	})
	if err != nil {
		return Statement{}, mapError(err)
	}
	return Statement{
		ID: statementID, AccountID: id, From: from, To: to,
		Status: "ready", Path: path, Totals: totals,
	}, nil
}

// WriteStatement renders entries as CSV into the configured directory.
func (s *Store) WriteStatement(id string, entries []walletdb.Entry) (string, error) {
	dir := s.statementsDir
	if dir == "" {
		return "", fmt.Errorf("wallet: WALLET_STATEMENTS_DIR is not configured")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("wallet: statement directory: %w", err)
	}
	path := filepath.Join(dir, id+".csv")
	f, err := os.Create(path)
	if err != nil {
		return "", fmt.Errorf("wallet: create statement: %w", err)
	}
	defer f.Close()

	w := csv.NewWriter(f)
	_ = w.Write([]string{"entry_id", "transaction_id", "account_id", "delta_minor", "currency", "created_at"})
	for _, e := range entries {
		_ = w.Write([]string{
			e.ID, e.TransactionID, e.AccountID, strconv.FormatInt(e.DeltaMinor, 10),
			e.Currency, e.CreatedAt.Time.UTC().Format(time.RFC3339),
		})
	}
	w.Flush()
	if err := w.Error(); err != nil {
		return "", fmt.Errorf("wallet: write statement: %w", err)
	}
	return path, nil
}

// Statement returns a generated statement by id.
func (s *Service) Statement(ctx context.Context, actor Actor, id string) (Statement, error) {
	if !actor.Has("command:execute") && !actor.Has("wallet:read") {
		return Statement{}, apperr.New(apperr.Forbidden, "reading a statement requires wallet:read")
	}
	row, err := s.store.q.GetStatement(ctx, id)
	if err != nil {
		return Statement{}, apperr.New(apperr.NotFound, "no such statement")
	}
	out := Statement{
		ID: row.ID, AccountID: row.AccountID, From: row.FromDate.Time,
		To: row.ToDate.Time, Status: row.Status,
	}
	if row.Path != nil {
		out.Path = *row.Path
	}
	_ = json.Unmarshal(row.Totals, &out.Totals)
	return out, nil
}

// auditRecord is a command's audit row, written in the command's own
// transaction: a command whose audit row cannot be written has not happened.
type auditRecord struct {
	Action  string
	Subject string // the account, when the command knows it up front
	Detail  map[string]any
}

func writeAudits(ctx context.Context, q *walletdb.Queries, actor Actor, audits []auditRecord) error {
	for _, a := range audits {
		payload, err := json.Marshal(a.Detail)
		if err != nil {
			return err
		}
		if err := q.InsertAudit(ctx, walletdb.InsertAuditParams{
			ID: ulid.Make().String(), Actor: actor.CreatedBy(), Action: a.Action,
			Subject: a.Subject, Detail: payload,
		}); err != nil {
			return fmt.Errorf("wallet: write audit: %w", err)
		}
	}
	return nil
}
