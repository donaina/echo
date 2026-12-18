package transfer

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/oklog/ulid/v2"

	"github.com/donaina/echo/internal/platform/caller"
	apperr "github.com/donaina/echo/internal/platform/errors"
	"github.com/donaina/echo/internal/transfer/transferdb"
)

// Dispute is a case linked to transactions. It moves no money.
type Dispute struct {
	ID             string
	CaseRef        string
	UserID         string
	TransactionIDs []string
	Reason         string
	Status         string
	OpenedBy       string
	CreatedAt      time.Time
}

// RegisterDispute records a case, once per case reference.
func (s *Store) RegisterDispute(ctx context.Context, actor caller.Identity, caseRef, userID, reason string, transactionIDs []string) (Dispute, error) {
	// The dispute and its audit row commit together: a case whose audit row
	// cannot be written is not registered, and a retry registers it whole.
	var row transferdb.Dispute
	err := pgx.BeginFunc(ctx, s.pool, func(db pgx.Tx) error {
		q := s.q.WithTx(db)
		var err error
		row, err = q.CreateDispute(ctx, transferdb.CreateDisputeParams{
			ID: ulid.Make().String(), TenantID: Tenant, CaseRef: caseRef,
			UserID: userID, TransactionIds: transactionIDs, Reason: reason, OpenedBy: actor.Subject,
		})
		if err != nil {
			return err
		}
		if err := q.InsertAudit(ctx, transferdb.InsertAuditParams{
			ID: ulid.Make().String(), Actor: actor.Subject, Action: "dispute.register",
			Subject: row.ID, Detail: mustJSON(map[string]any{
				"case_ref": caseRef, "reason": reason, "transaction_ids": transactionIDs,
			}),
		}); err != nil {
			return fmt.Errorf("transfer: audit dispute: %w", err)
		}
		return nil
	})
	if err == pgx.ErrNoRows {
		existing, getErr := s.q.GetDisputeByCase(ctx, transferdb.GetDisputeByCaseParams{
			TenantID: Tenant, CaseRef: caseRef,
		})
		if getErr != nil {
			return Dispute{}, fmt.Errorf("transfer: read dispute: %w", getErr)
		}
		return disputeFromRow(existing), nil
	}
	if err != nil {
		return Dispute{}, fmt.Errorf("transfer: register dispute: %w", err)
	}
	return disputeFromRow(row), nil
}

// Dispute returns a case.
func (s *Store) Dispute(ctx context.Context, id string) (Dispute, error) {
	row, err := s.q.GetDispute(ctx, id)
	if err == pgx.ErrNoRows {
		return Dispute{}, ErrNotFound
	}
	if err != nil {
		return Dispute{}, fmt.Errorf("transfer: get dispute: %w", err)
	}
	return disputeFromRow(row), nil
}

// RegisterDispute is the command entry point: operator scope, a reason, and a
// case reference that makes the command idempotent beyond its key.
func (s *Service) RegisterDispute(ctx context.Context, actor caller.Identity, caseRef, userID, reason string, transactionIDs []string) (Dispute, error) {
	if !actor.Has("command:execute") {
		return Dispute{}, apperr.New(apperr.Forbidden, "registering a dispute requires command:execute")
	}
	if caseRef == "" || reason == "" || userID == "" || len(transactionIDs) == 0 {
		return Dispute{}, validation("dispute", "case_ref, user_id, reason and transaction_ids are required")
	}
	return s.store.RegisterDispute(ctx, actor, caseRef, userID, reason, transactionIDs)
}

func disputeFromRow(r transferdb.Dispute) Dispute {
	return Dispute{
		ID: r.ID, CaseRef: r.CaseRef, UserID: r.UserID, TransactionIDs: r.TransactionIds,
		Reason: r.Reason, Status: r.Status, OpenedBy: r.OpenedBy, CreatedAt: r.CreatedAt.Time,
	}
}

func mustJSON(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}
