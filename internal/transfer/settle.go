package transfer

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/oklog/ulid/v2"

	"github.com/donaina/echo/internal/platform/caller"
	apperr "github.com/donaina/echo/internal/platform/errors"
	"github.com/donaina/echo/internal/transfer/transferdb"
)

// SettleScope is what proposing and approving a settlement both need.
const SettleScope = "transfer:settle"

// What a proposal says happened, and where the proposal stands.
const (
	OutcomeApplied = "applied"
	OutcomeRefused = "refused"

	ProposalOpen      = "open"
	ProposalApproved  = "approved"
	ProposalOvertaken = "overtaken" // the switch answered; its answer stands
)

// Proposal is one operator's account of what happened to a transfer the
// switch cannot explain. It has no effect until another operator approves it.
type Proposal struct {
	ID         string
	TransferID string
	SessionID  string
	Outcome    string
	Reason     string
	Evidence   string
	Status     string
	ProposedBy string
	ApprovedBy *string
	CreatedAt  time.Time
}

// ProposeCommand is the first operator's instruction. SessionID is needed only
// when no instruction was recorded for the transfer.
type ProposeCommand struct {
	TransferID string
	SessionID  string
	Outcome    string
	Reason     string
	Evidence   string
}

// ProposeSettlement records what an operator learned. It changes nothing else.
// A newer proposal replaces an open one, so approval is always of the exact
// proposal the second operator read.
func (s *Service) ProposeSettlement(ctx context.Context, actor caller.Identity, cmd ProposeCommand) (Proposal, error) {
	if err := maySettle(actor); err != nil {
		return Proposal{}, err
	}
	id, err := requireID("transfer_id", cmd.TransferID)
	if err != nil {
		return Proposal{}, err
	}
	cmd.TransferID = id
	cmd.SessionID = strings.TrimSpace(cmd.SessionID)
	if cmd.Outcome != OutcomeApplied && cmd.Outcome != OutcomeRefused {
		return Proposal{}, validation("outcome", "must be applied or refused")
	}
	if cmd.Reason = strings.TrimSpace(cmd.Reason); cmd.Reason == "" {
		return Proposal{}, validation("reason", "a command must say why")
	}
	if cmd.Evidence = strings.TrimSpace(cmd.Evidence); cmd.Evidence == "" {
		return Proposal{}, validation("evidence", "must name the bank's reference or settlement report")
	}
	return s.store.proposeSettlement(ctx, actor.Subject, cmd)
}

// ApproveSettlement is the second operator's agreement. The switch is asked
// once more first: a definite answer from it closes the proposal, and the saga
// follows the switch. One that cannot be reached has not been asked, so
// nothing is settled until it can be.
func (s *Service) ApproveSettlement(ctx context.Context, actor caller.Identity, proposalID, reason string) (Proposal, error) {
	if err := maySettle(actor); err != nil {
		return Proposal{}, err
	}
	id, err := requireID("proposal_id", proposalID)
	if err != nil {
		return Proposal{}, err
	}
	if reason = strings.TrimSpace(reason); reason == "" {
		return Proposal{}, validation("reason", "a command must say why")
	}
	p, err := s.store.Proposal(ctx, id)
	if err != nil {
		return Proposal{}, err
	}
	if p.ProposedBy == actor.Subject {
		return Proposal{}, apperr.New(apperr.Forbidden, "a proposal is approved by someone other than its author")
	}
	if p.Status != ProposalOpen {
		return Proposal{}, proposalClosed(p.Status)
	}

	overtaken := false
	switch _, err := s.store.OutboundInstruction(ctx, p.TransferID); {
	case errors.Is(err, ErrNotFound):
		// Sent, if it was, before instructions were recorded. There is
		// nothing to ask about; the proposal names the session.
	case err != nil:
		return Proposal{}, err
	default:
		answer, err := s.destination.Enquiry(ctx, p.TransferID)
		if err != nil {
			return Proposal{}, apperr.New(apperr.DependencyUnavailable,
				"the switch could not be asked; approve again when it can")
		}
		overtaken = answer.Status != Unknown
	}

	p, err = s.store.closeProposal(ctx, actor.Subject, p, reason, overtaken)
	if err == nil && s.wake != nil {
		s.wake()
	}
	return p, err
}

// Settlement returns a proposal, for the operator asked to approve it.
func (s *Service) Settlement(ctx context.Context, actor caller.Identity, id string) (Proposal, error) {
	if err := maySettle(actor); err != nil {
		return Proposal{}, err
	}
	id, err := requireID("proposal_id", id)
	if err != nil {
		return Proposal{}, err
	}
	return s.store.Proposal(ctx, id)
}

func maySettle(actor caller.Identity) error {
	if !actor.Has(SettleScope) || strings.TrimSpace(actor.Subject) == "" {
		return apperr.New(apperr.Forbidden, "settling a transfer requires "+SettleScope)
	}
	return nil
}

func proposalClosed(status string) error {
	return apperr.New(apperr.Conflict, "the proposal is already "+status)
}

// Proposal returns one settlement proposal.
func (s *Store) Proposal(ctx context.Context, id string) (Proposal, error) {
	row, err := s.q.GetProposal(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return Proposal{}, apperr.New(apperr.NotFound, "no settlement proposal with that id")
	}
	if err != nil {
		return Proposal{}, fmt.Errorf("transfer: get proposal: %w", err)
	}
	return proposalFromRow(row), nil
}

func (s *Store) proposeSettlement(ctx context.Context, by string, cmd ProposeCommand) (Proposal, error) {
	var out Proposal
	err := pgx.BeginFunc(ctx, s.pool, func(db pgx.Tx) error {
		q := s.q.WithTx(db)
		saga, err := lockUnknown(ctx, q, cmd.TransferID, by)
		if err != nil {
			return err
		}
		sent, err := q.GetOutboundInstruction(ctx, saga.ID)
		switch {
		case err == nil:
			if cmd.SessionID != "" && cmd.SessionID != sent.SessionID {
				return validation("session_id", "the instruction went out in "+sent.SessionID)
			}
			cmd.SessionID = sent.SessionID
		case !errors.Is(err, pgx.ErrNoRows):
			return err
		case cmd.SessionID == "":
			return validation("session_id", "is required: no instruction was recorded for this transfer")
		}
		if err := sessionAllows(ctx, q, saga, cmd.SessionID, cmd.Outcome); err != nil {
			return err
		}
		if err := q.SupersedeProposals(ctx, saga.ID); err != nil {
			return err
		}
		row, err := q.CreateProposal(ctx, transferdb.CreateProposalParams{
			ID: ulid.Make().String(), TransferID: saga.ID, SessionID: cmd.SessionID,
			Outcome: cmd.Outcome, Reason: cmd.Reason, Evidence: cmd.Evidence, ProposedBy: by,
		})
		if err != nil {
			return err
		}
		out = proposalFromRow(row)
		if err := auditSettlement(ctx, q, by, "transfer.settleUnknown.propose", out, cmd.Reason); err != nil {
			return err
		}
		return bindKey(ctx, q, out.ID)
	})
	return out, settleError("propose settlement", err)
}

// closeProposal applies an approved proposal, or closes one the switch or the
// saga overtook. The saga, the instruction, the proposal and the audit row are
// one transaction: all of the settlement happened, or none of it.
func (s *Store) closeProposal(ctx context.Context, by string, p Proposal, reason string, overtaken bool) (Proposal, error) {
	var out Proposal
	err := pgx.BeginFunc(ctx, s.pool, func(db pgx.Tx) error {
		q := s.q.WithTx(db)
		saga, err := lockUnknown(ctx, q, p.TransferID, by)
		if errors.Is(err, errNotUnknown) {
			overtaken = true
		} else if err != nil {
			return err
		}
		if !overtaken {
			if err := sessionAllows(ctx, q, saga, p.SessionID, p.Outcome); err != nil {
				return err
			}
			if overtaken, err = settleSaga(ctx, q, saga, p); err != nil {
				return err
			}
		}
		status := ProposalApproved
		if overtaken {
			status = ProposalOvertaken
		}
		row, err := q.CloseProposal(ctx, transferdb.CloseProposalParams{
			ID: p.ID, Status: status, ApprovedBy: &by,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return proposalClosed("closed")
		}
		if err != nil {
			return err
		}
		out = proposalFromRow(row)
		if err := auditSettlement(ctx, q, by, "transfer.settleUnknown.approve", out, reason); err != nil {
			return err
		}
		return bindKey(ctx, q, out.ID)
	})
	return out, settleError("approve settlement", err)
}

// settleSaga gives the saga the operators' answer in place of the switch's.
// It moves no money: the saga captures or releases the hold as it always does.
// overtaken means the switch answered after it was last asked.
func settleSaga(ctx context.Context, q *transferdb.Queries, saga transferdb.TransferSaga, p Proposal) (overtaken bool, err error) {
	status := Applied
	if p.Outcome == OutcomeRefused {
		status = Rejected
	}
	detail := "settled by operators, proposal " + p.ID

	// The day's settlement counts instructions, so it must hear this too.
	n, err := q.SettleUnknownInstruction(ctx, transferdb.SettleUnknownInstructionParams{
		InstructionID: saga.ID, NewStatus: status.String(), Detail: &detail,
	})
	if err != nil {
		return false, err
	}
	if n == 0 {
		_, err := q.GetOutboundInstruction(ctx, saga.ID)
		if err == nil {
			return true, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return false, err
		}
		if err := recordSettled(ctx, q, saga, p, status, detail); err != nil {
			return false, err
		}
	}

	if status == Applied {
		session, err := q.GetRailSession(ctx, p.SessionID)
		if err != nil {
			return false, err
		}
		_, err = q.MarkSagaApplied(ctx, transferdb.MarkSagaAppliedParams{
			ID: saga.ID, FromState: StateResolving, ValueDate: session.BusinessDate,
		})
		return false, err
	}
	to, why := StateReleasing, "destination_rejected"
	if saga.CaptureTxID != nil {
		to = StateCompensating
	}
	_, err = q.AdvanceSaga(ctx, transferdb.AdvanceSagaParams{
		ID: saga.ID, State: StateResolving, State_2: to, FailureReason: &why,
	})
	return false, err
}

// recordSettled writes the instruction nobody recorded, already answered, in
// the session the operators found it in.
func recordSettled(ctx context.Context, q *transferdb.Queries, row transferdb.TransferSaga, p Proposal, status CreditStatus, detail string) error {
	saga, err := sagaFromRow(row)
	if err != nil {
		return err
	}
	id := ulid.Make().String()
	if _, err := q.CreateRailInstruction(ctx, transferdb.CreateRailInstructionParams{
		ID: id, SessionID: p.SessionID, Direction: "outbound",
		InstructionID: saga.ID, ReferenceNumber: saga.ID,
		AccountID: saga.Request.FromAccount, DestinationAccount: saga.Request.Destination,
		AmountMinor: saga.Request.AmountMinor, Currency: saga.Request.Currency, Status: status.String(),
	}); err != nil {
		return err
	}
	return q.UpdateRailInstruction(ctx, transferdb.UpdateRailInstructionParams{
		ID: id, NewStatus: status.String(), Detail: &detail,
	})
}

var errNotUnknown = apperr.New(apperr.Conflict, "the transfer's outcome is not unknown")

// lockUnknown locks a saga that is waiting for an answer nobody has. The
// customer who sent the transfer may not settle it, whatever scopes they hold.
func lockUnknown(ctx context.Context, q *transferdb.Queries, id, by string) (transferdb.TransferSaga, error) {
	saga, err := q.LockSaga(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return saga, apperr.New(apperr.TransferNotFound, "no transfer with that id")
	}
	if err != nil {
		return saga, err
	}
	if saga.CreatedBy == by {
		return saga, apperr.New(apperr.Forbidden, "a transfer is not settled by the person who sent it")
	}
	if saga.State != StateResolving {
		return saga, errNotUnknown
	}
	return saga, nil
}

// sessionAllows checks the session the transfer went out in. A refusal waits
// until its business date and cut-off have passed: before that the switch may
// still pay, and the released money would be gone twice.
func sessionAllows(ctx context.Context, q *transferdb.Queries, saga transferdb.TransferSaga, sessionID, outcome string) error {
	session, err := q.GetRailSession(ctx, sessionID)
	if errors.Is(err, pgx.ErrNoRows) {
		return validation("session_id", "is not a rail session")
	}
	if err != nil {
		return err
	}
	if session.BusinessDate.Time.Before(saga.CreatedAt.Time.UTC().Truncate(24 * time.Hour)) {
		return validation("session_id", "is from before the transfer was made")
	}
	if outcome != OutcomeRefused {
		return nil
	}
	ends := session.BusinessDate.Time.AddDate(0, 0, 1)
	if session.CutoffAt.Time.After(ends) {
		ends = session.CutoffAt.Time
	}
	if time.Now().Before(ends) {
		return apperr.New(apperr.SettlementCycleOpen,
			"the switch may still pay this transfer; it can be refused after "+ends.UTC().Format(time.RFC3339))
	}
	return nil
}

func auditSettlement(ctx context.Context, q *transferdb.Queries, by, action string, p Proposal, reason string) error {
	if err := q.InsertAudit(ctx, transferdb.InsertAuditParams{
		ID: ulid.Make().String(), Actor: by, Action: action, Subject: p.TransferID,
		Detail: mustJSON(map[string]any{
			"proposal_id": p.ID, "outcome": p.Outcome, "session_id": p.SessionID,
			"evidence": p.Evidence, "status": p.Status, "reason": reason,
		}),
	}); err != nil {
		return fmt.Errorf("audit: %w", err)
	}
	return nil
}

// settleError keeps a typed refusal and names anything else.
func settleError(step string, err error) error {
	var typed *apperr.Error
	if err == nil || errors.As(err, &typed) {
		return err
	}
	return fmt.Errorf("transfer: %s: %w", step, err)
}

func proposalFromRow(r transferdb.SettlementProposal) Proposal {
	return Proposal{
		ID: r.ID, TransferID: r.TransferID, SessionID: r.SessionID, Outcome: r.Outcome,
		Reason: r.Reason, Evidence: r.Evidence, Status: r.Status,
		ProposedBy: r.ProposedBy, ApprovedBy: r.ApprovedBy, CreatedAt: r.CreatedAt.Time,
	}
}
