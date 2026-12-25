package wallet

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/oklog/ulid/v2"

	"github.com/donaina/echo/internal/ledger"
	apperr "github.com/donaina/echo/internal/platform/errors"
	"github.com/donaina/echo/internal/wallet/posting"
	"github.com/donaina/echo/internal/wallet/walletdb"
)

// SettleScope is what settling a refused posting needs (ADR 0013).
const SettleScope = "posting:settle"

// How a refused posting ends, and where its settlement stands.
const (
	OutcomeBooked  = "booked"  // the core has booked it after all
	OutcomeReverse = "reverse" // the movement is undone in the ledger

	SettlementOpen       = "open"
	SettlementSettled    = "settled"
	SettlementSuperseded = "superseded"
	SettlementOvertaken  = "overtaken" // the core booked it; its answer stands
)

// RefusedSettlement is what operators did about a posting the core refused.
type RefusedSettlement struct {
	ID            string
	PostingID     string
	Reference     string
	AccountID     string
	OperationType string
	AmountMinor   int64
	Currency      string
	Outcome       string
	Reason        string
	Evidence      string
	Status        string
	ProposedBy    string
	ApprovedBy    *string
	ReversalID    *string
	AccountStatus string
	CreatedAt     time.Time
}

// SettleRefusedCommand is an operator's instruction.
type SettleRefusedCommand struct {
	Reference string
	Outcome   string
	Reason    string
	Evidence  string
}

// SettleRefused settles a posting the core now says it booked, or proposes a
// reversal for another operator to approve.
func (s *Service) SettleRefused(ctx context.Context, actor Actor, cmd SettleRefusedCommand) (RefusedSettlement, error) {
	if err := maySettle(actor); err != nil {
		return RefusedSettlement{}, err
	}
	if cmd.Reference = strings.TrimSpace(cmd.Reference); cmd.Reference == "" {
		return RefusedSettlement{}, validation("reference_number", "must not be empty")
	}
	if cmd.Outcome != OutcomeBooked && cmd.Outcome != OutcomeReverse {
		return RefusedSettlement{}, validation("outcome", "must be booked or reverse")
	}
	if cmd.Reason = strings.TrimSpace(cmd.Reason); cmd.Reason == "" {
		return RefusedSettlement{}, validation("reason", "a command must say why")
	}
	if cmd.Evidence = strings.TrimSpace(cmd.Evidence); cmd.Evidence == "" {
		return RefusedSettlement{}, validation("evidence", "must name what shows it, such as the core's booking or ticket")
	}
	p, err := s.store.q.PostingByReference(ctx, cmd.Reference)
	if errors.Is(err, pgx.ErrNoRows) {
		return RefusedSettlement{}, apperr.New(apperr.NotFound, "no posting with that reference")
	}
	if err != nil {
		return RefusedSettlement{}, mapError(err)
	}
	if err := s.store.settleable(ctx, actor, p); err != nil {
		return RefusedSettlement{}, err
	}
	if cmd.Outcome == OutcomeReverse {
		return s.store.proposeReversal(ctx, actor, p, cmd)
	}
	answer, err := s.askCore(ctx, p.ReferenceNumber)
	if err != nil {
		return RefusedSettlement{}, err
	}
	if answer.Status != posting.Posted {
		return RefusedSettlement{}, apperr.New(apperr.Conflict,
			"the core still says it refused this posting; it must book it under the same reference first")
	}
	return s.store.settleBooked(ctx, actor, p, answer.CoreRef, cmd)
}

// ApproveRefused is the second operator's agreement to a reversal. The core is
// asked once more first: if it has booked the movement since, that stands.
func (s *Service) ApproveRefused(ctx context.Context, actor Actor, id, reason, correlationID string) (RefusedSettlement, error) {
	out, err := s.RefusedSettlement(ctx, actor, id)
	if err != nil {
		return RefusedSettlement{}, err
	}
	if reason = strings.TrimSpace(reason); reason == "" {
		return RefusedSettlement{}, validation("reason", "a command must say why")
	}
	if out.ProposedBy == actor.Subject {
		return RefusedSettlement{}, apperr.New(apperr.Forbidden, "a reversal is approved by someone other than its author")
	}
	if out.Status != SettlementOpen {
		return RefusedSettlement{}, settlementClosed(out.Status)
	}
	p, err := s.store.q.GetPosting(ctx, out.PostingID)
	if err != nil {
		return RefusedSettlement{}, mapError(err)
	}
	if err := s.store.settleable(ctx, actor, p); err != nil {
		return RefusedSettlement{}, err
	}
	answer, err := s.askCore(ctx, p.ReferenceNumber)
	if err != nil {
		return RefusedSettlement{}, err
	}
	if answer.Status == posting.Posted {
		return s.store.overtake(ctx, actor, p, answer.CoreRef, out, reason)
	}
	return s.store.reverseRefused(ctx, actor, p, out, reason, correlationID)
}

// RefusedSettlement returns one, for the operator asked to approve it.
func (s *Service) RefusedSettlement(ctx context.Context, actor Actor, id string) (RefusedSettlement, error) {
	if err := maySettle(actor); err != nil {
		return RefusedSettlement{}, err
	}
	id, err := requireID("settlement_id", id)
	if err != nil {
		return RefusedSettlement{}, err
	}
	row, err := s.store.q.GetPostingSettlement(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return RefusedSettlement{}, apperr.New(apperr.NotFound, "no settlement with that id")
	}
	if err != nil {
		return RefusedSettlement{}, mapError(err)
	}
	p, err := s.store.q.GetPosting(ctx, row.PostingID)
	if err != nil {
		return RefusedSettlement{}, mapError(err)
	}
	return settlementFrom(ctx, s.store.q, row, p)
}

// askCore returns the core's definite answer. Anything else settles nothing
// (Article VII).
func (s *Service) askCore(ctx context.Context, reference string) (posting.Result, error) {
	if s.core == nil {
		return posting.Result{}, apperr.New(apperr.DependencyUnavailable, "the core is not configured")
	}
	answer, err := s.core.Enquire(ctx, reference)
	if err != nil || (answer.Status != posting.Posted && answer.Status != posting.Rejected) {
		return posting.Result{}, apperr.New(apperr.DependencyUnavailable,
			"the core did not say what happened; nothing was changed, try again")
	}
	return answer, nil
}

func maySettle(actor Actor) error {
	if !actor.Has(SettleScope) || strings.TrimSpace(actor.Subject) == "" {
		return apperr.New(apperr.Forbidden, "settling a posting requires "+SettleScope)
	}
	return nil
}

func settlementClosed(status string) error {
	return apperr.New(apperr.Conflict, "the settlement is already "+status)
}

var errNotRefused = apperr.New(apperr.Conflict, "the core has not refused this posting, or it is already settled")

// settleable refuses early what the write would refuse: a posting that is not
// refused, and an operator settling their own account.
func (s *Store) settleable(ctx context.Context, actor Actor, p walletdb.Posting) error {
	acc, err := s.Account(ctx, p.AccountID)
	if err != nil {
		return err
	}
	if actor.owns(acc) {
		return apperr.New(apperr.Forbidden, "a posting is not settled by the account's owner")
	}
	if p.Status != "rejected" && p.Status != "resolved-rejected" {
		return errNotRefused
	}
	return nil
}

func (s *Store) proposeReversal(ctx context.Context, actor Actor, p walletdb.Posting, cmd SettleRefusedCommand) (RefusedSettlement, error) {
	if p.OperationType != string(ledger.FundWallet) && p.OperationType != string(ledger.WithdrawWallet) {
		return RefusedSettlement{}, validation("outcome", "only a funding or a withdrawal can be reversed")
	}
	// The switch has moved this money already. A reversal here would leave the
	// ledger disagreeing with it.
	rail, err := s.q.TouchesRail(ctx, p.TransactionID)
	if err != nil {
		return RefusedSettlement{}, mapError(err)
	}
	if rail {
		return RefusedSettlement{}, validation("outcome", "money that moved through the switch cannot be reversed here")
	}
	var out RefusedSettlement
	err = s.withAccountLocks(ctx, []string{p.AccountID}, func(ctx context.Context, q *walletdb.Queries, _ map[string]ledger.Account) error {
		now, err := q.GetPosting(ctx, p.ID)
		if err != nil {
			return err
		}
		if now.Status != p.Status {
			return errNotRefused
		}
		if err := q.ReplacePostingSettlements(ctx, walletdb.ReplacePostingSettlementsParams{
			PostingID: p.ID, Status: SettlementSuperseded,
		}); err != nil {
			return err
		}
		out, err = createSettlement(ctx, q, actor, p, cmd, SettlementOpen)
		if err != nil {
			return err
		}
		return bindKey(ctx, q, out.ID)
	})
	return out, err
}

// settleBooked records that the core has the movement, on the core's word.
func (s *Store) settleBooked(ctx context.Context, actor Actor, p walletdb.Posting, coreRef string, cmd SettleRefusedCommand) (RefusedSettlement, error) {
	var out RefusedSettlement
	err := s.withAccountLocks(ctx, []string{p.AccountID}, func(ctx context.Context, q *walletdb.Queries, _ map[string]ledger.Account) error {
		if err := finishRefused(ctx, q, p, "resolved-posted", coreRef); err != nil {
			return err
		}
		if err := q.ReplacePostingSettlements(ctx, walletdb.ReplacePostingSettlementsParams{
			PostingID: p.ID, Status: SettlementOvertaken,
		}); err != nil {
			return err
		}
		var err error
		if out, err = createSettlement(ctx, q, actor, p, cmd, SettlementSettled); err != nil {
			return err
		}
		return bindKey(ctx, q, out.ID)
	})
	return out, err
}

// overtake closes a proposed reversal the core has made wrong by booking the
// movement.
func (s *Store) overtake(ctx context.Context, actor Actor, p walletdb.Posting, coreRef string, prop RefusedSettlement, reason string) (RefusedSettlement, error) {
	var out RefusedSettlement
	err := s.withAccountLocks(ctx, []string{p.AccountID}, func(ctx context.Context, q *walletdb.Queries, _ map[string]ledger.Account) error {
		if err := finishRefused(ctx, q, p, "resolved-posted", coreRef); err != nil {
			return err
		}
		var err error
		if out, err = closeSettlement(ctx, q, actor, p, prop, SettlementOvertaken, nil, reason); err != nil {
			return err
		}
		return bindKey(ctx, q, out.ID)
	})
	return out, err
}

// reverseRefused undoes the movement in the ledger. The reversal, the posting,
// the account, the settlement and the audit row are one transaction.
func (s *Store) reverseRefused(ctx context.Context, actor Actor, p walletdb.Posting, prop RefusedSettlement, reason, correlationID string) (RefusedSettlement, error) {
	var out RefusedSettlement
	err := pgx.BeginFunc(ctx, s.pool, func(db pgx.Tx) error {
		q := s.q.WithTx(db)
		reversal, err := reverseIn(ctx, q, p.TransactionID, actor.CreatedBy(), correlationID, prop.Reason, time.Now().UTC(),
			func(locked map[string]ledger.Account) error {
				// First, so that a second approval at once hears that it is
				// settled, and before the reversal is written, so that none is
				// sent to a core with nothing to undo. The reversal binds the
				// request's idempotency key.
				if err := finishRefused(ctx, q, p, "canceled", ""); err != nil {
					return err
				}
				if err := creditable(locked[p.AccountID]); err != nil {
					return err
				}
				if p.OperationType != string(ledger.FundWallet) {
					return nil
				}
				available, err := availableIn(ctx, q, p.AccountID)
				if err == nil && available < p.AmountMinor {
					err = insufficient(available, ledger.AmountMinor(p.AmountMinor), p.Currency)
				}
				return err
			})
		if err != nil {
			return err
		}
		out, err = closeSettlement(ctx, q, actor, p, prop, SettlementSettled, &reversal.ID, reason)
		return err
	})
	return out, mapError(err)
}

// finishRefused gives a refused posting its end, and reopens its account when
// no other refusal is left. The caller holds the account's lock.
func finishRefused(ctx context.Context, q *walletdb.Queries, p walletdb.Posting, status, coreRef string) error {
	n, err := q.SettleRefusedPosting(ctx, walletdb.SettleRefusedPostingParams{
		ID: p.ID, NewStatus: status, CoreRef: coreRef,
	})
	if err != nil {
		return err
	}
	if n == 0 {
		return errNotRefused
	}
	_, err = q.ReopenAccount(ctx, p.AccountID)
	return err
}

func createSettlement(ctx context.Context, q *walletdb.Queries, actor Actor, p walletdb.Posting, cmd SettleRefusedCommand, status string) (RefusedSettlement, error) {
	row, err := q.CreatePostingSettlement(ctx, walletdb.CreatePostingSettlementParams{
		ID: ulid.Make().String(), PostingID: p.ID, Outcome: cmd.Outcome, Reason: cmd.Reason,
		Evidence: cmd.Evidence, Status: status, ProposedBy: actor.Subject,
	})
	if err != nil {
		return RefusedSettlement{}, err
	}
	action := "posting.settleRefused"
	if status == SettlementOpen {
		action += ".propose"
	}
	return auditSettlement(ctx, q, actor, action, row, p, cmd.Reason)
}

func closeSettlement(ctx context.Context, q *walletdb.Queries, actor Actor, p walletdb.Posting, prop RefusedSettlement, status string, reversal *string, reason string) (RefusedSettlement, error) {
	row, err := q.ClosePostingSettlement(ctx, walletdb.ClosePostingSettlementParams{
		ID: prop.ID, Status: status, ApprovedBy: &actor.Subject, TransactionID: reversal,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return RefusedSettlement{}, settlementClosed("closed")
	}
	if err != nil {
		return RefusedSettlement{}, err
	}
	return auditSettlement(ctx, q, actor, "posting.settleRefused.approve", row, p, reason)
}

func auditSettlement(ctx context.Context, q *walletdb.Queries, actor Actor, action string, row walletdb.PostingSettlement, p walletdb.Posting, reason string) (RefusedSettlement, error) {
	out, err := settlementFrom(ctx, q, row, p)
	if err != nil {
		return RefusedSettlement{}, err
	}
	return out, writeAudits(ctx, q, actor, []auditRecord{{
		Action: action, Subject: p.AccountID, Detail: map[string]any{
			"settlement_id": out.ID, "reference_number": out.Reference, "outcome": out.Outcome,
			"status": out.Status, "evidence": out.Evidence, "reversal_id": out.ReversalID,
			"account_status": out.AccountStatus, "reason": reason,
		},
	}})
}

func settlementFrom(ctx context.Context, q *walletdb.Queries, r walletdb.PostingSettlement, p walletdb.Posting) (RefusedSettlement, error) {
	acc, err := q.GetAccount(ctx, p.AccountID)
	if err != nil {
		return RefusedSettlement{}, mapError(err)
	}
	return RefusedSettlement{
		ID: r.ID, PostingID: p.ID, Reference: p.ReferenceNumber, AccountID: p.AccountID,
		OperationType: p.OperationType, AmountMinor: p.AmountMinor, Currency: p.Currency,
		Outcome: r.Outcome, Reason: r.Reason, Evidence: r.Evidence, Status: r.Status,
		ProposedBy: r.ProposedBy, ApprovedBy: r.ApprovedBy, ReversalID: r.TransactionID,
		AccountStatus: acc.Status, CreatedAt: r.CreatedAt.Time,
	}, nil
}
