package transfer

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/oklog/ulid/v2"

	"github.com/donaina/echo/internal/platform/events"
	"github.com/donaina/echo/internal/transfer/transferdb"
)

// RailSession is one day's window with the switch.
type RailSession struct {
	ID           string
	BusinessDate time.Time
	OpenedAt     time.Time
	CutoffAt     time.Time
	State        string
}

// RailInstruction is one movement across the rail, in either direction.
type RailInstruction struct {
	ID                 string
	SessionID          string
	Direction          string
	InstructionID      string
	ReferenceNumber    string
	AccountID          string
	DestinationAccount string
	AmountMinor        int64
	Currency           string
	Status             string
	RailRef            *string
	Code               *string
	Detail             *string
}

// SettlementCurrency is the currency the platform settles in every day, whether
// or not anything moved.
const SettlementCurrency = "NGN"

// SettlementCycle is the net position with the switch for a day.
type SettlementCycle struct {
	ID               string
	BusinessDate     time.Time
	Currency         string
	InboundMinor     int64
	OutboundMinor    int64
	NetPositionMinor int64
	ClosedAt         time.Time
}

// EnsureSession opens (or finds) the session for a business date.
func (s *Store) EnsureSession(ctx context.Context, id string, day, opens, cutoff time.Time) (RailSession, error) {
	row, err := s.q.EnsureRailSession(ctx, transferdb.EnsureRailSessionParams{
		ID:           id,
		BusinessDate: pgtype.Date{Time: day, Valid: true},
		OpenedAt:     pgtype.Timestamptz{Time: opens, Valid: true},
		CutoffAt:     pgtype.Timestamptz{Time: cutoff, Valid: true},
	})
	if err != nil {
		return RailSession{}, fmt.Errorf("transfer: ensure rail session: %w", err)
	}
	return sessionFromRow(row), nil
}

// Session returns one rail session.
func (s *Store) Session(ctx context.Context, id string) (RailSession, error) {
	row, err := s.q.GetRailSession(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return RailSession{}, ErrNotFound
	}
	if err != nil {
		return RailSession{}, fmt.Errorf("transfer: get rail session: %w", err)
	}
	return sessionFromRow(row), nil
}

// RecordInstruction inserts an instruction once. It returns existing=true when
// the rail delivered the same instruction again, which is a duplicate delivery
// and must change nothing.
func (s *Store) RecordInstruction(ctx context.Context, ins RailInstruction) (RailInstruction, bool, error) {
	n, err := s.q.CreateRailInstruction(ctx, transferdb.CreateRailInstructionParams{
		ID:                 ins.ID,
		SessionID:          ins.SessionID,
		Direction:          ins.Direction,
		InstructionID:      ins.InstructionID,
		ReferenceNumber:    ins.ReferenceNumber,
		AccountID:          ins.AccountID,
		DestinationAccount: ins.DestinationAccount,
		AmountMinor:        ins.AmountMinor,
		Currency:           ins.Currency,
		Status:             ins.Status,
	})
	if err != nil {
		return RailInstruction{}, false, fmt.Errorf("transfer: record rail instruction: %w", err)
	}
	if n == 1 {
		return ins, false, nil
	}
	existing, err := s.Instruction(ctx, ins.SessionID, ins.Direction, ins.InstructionID)
	if err != nil {
		return RailInstruction{}, false, err
	}
	return existing, true, nil
}

// Instruction looks an instruction up by its rail identity.
func (s *Store) Instruction(ctx context.Context, sessionID, direction, instructionID string) (RailInstruction, error) {
	row, err := s.q.GetRailInstruction(ctx, transferdb.GetRailInstructionParams{
		SessionID: sessionID, Direction: direction, InstructionID: instructionID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return RailInstruction{}, ErrNotFound
	}
	if err != nil {
		return RailInstruction{}, fmt.Errorf("transfer: get rail instruction: %w", err)
	}
	return instructionFromRow(row), nil
}

// OutboundInstruction looks up what was sent for a transfer, whichever session
// it went out in.
func (s *Store) OutboundInstruction(ctx context.Context, instructionID string) (RailInstruction, error) {
	row, err := s.q.GetOutboundInstruction(ctx, instructionID)
	if errors.Is(err, pgx.ErrNoRows) {
		return RailInstruction{}, ErrNotFound
	}
	if err != nil {
		return RailInstruction{}, fmt.Errorf("transfer: get outbound instruction: %w", err)
	}
	return instructionFromRow(row), nil
}

// SaveNameEnquiry keeps the switch's enquiry reference for a transfer. The
// first answer stands.
func (s *Store) SaveNameEnquiry(ctx context.Context, transferID, ref string) error {
	if err := s.q.SaveNameEnquiry(ctx, transferdb.SaveNameEnquiryParams{
		TransferID: transferID, EnquiryRef: ref,
	}); err != nil {
		return fmt.Errorf("transfer: save name enquiry: %w", err)
	}
	return nil
}

// NameEnquiry returns the switch's enquiry reference for a transfer.
func (s *Store) NameEnquiry(ctx context.Context, transferID string) (string, error) {
	ref, err := s.q.GetNameEnquiry(ctx, transferID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("transfer: get name enquiry: %w", err)
	}
	return ref, nil
}

// UpdateInstruction records the switch's answer.
func (s *Store) UpdateInstruction(ctx context.Context, id, status, railRef, code, detail string) error {
	return s.q.UpdateRailInstruction(ctx, transferdb.UpdateRailInstructionParams{
		ID: id, NewStatus: status, RailRef: nullableStr(railRef),
		Code: nullableStr(code), Detail: nullableStr(detail),
	})
}

// SettleCycle closes the day's position from the instructions that moved
// money: what the switch says it will settle, computed from what it said it
// did.
func (s *Store) SettleCycle(ctx context.Context, day time.Time, currency string) (SettlementCycle, error) {
	row, err := s.q.CloseSettlementCycle(ctx, transferdb.CloseSettlementCycleParams{
		ID:           ulid.Make().String(),
		BusinessDate: pgtype.Date{Time: day, Valid: true},
		Currency:     currency,
	})
	if err != nil {
		return SettlementCycle{}, fmt.Errorf("transfer: settle cycle: %w", err)
	}
	return cycleFromRow(row), nil
}

// CloseDueCycles closes every day whose sessions are past their cut-off and
// that nobody has closed, and returns those days.
func (s *Store) CloseDueCycles(ctx context.Context) ([]time.Time, error) {
	due, err := s.q.DueCycles(ctx, SettlementCurrency)
	if err != nil {
		return nil, fmt.Errorf("transfer: due cycles: %w", err)
	}
	var closed []time.Time
	for _, c := range due {
		if _, err := s.SettleCycle(ctx, c.BusinessDate.Time, c.Currency); err != nil {
			return closed, err
		}
		closed = append(closed, c.BusinessDate.Time)
	}
	return closed, nil
}

// RecheckCycles closes again every past day whose instructions changed after it
// was closed, and returns those days. Reconciliation sees the new closing time
// and compares the day with the ledger again.
func (s *Store) RecheckCycles(ctx context.Context) ([]time.Time, error) {
	touched, err := s.q.TouchedCycles(ctx)
	if err != nil {
		return nil, fmt.Errorf("transfer: touched cycles: %w", err)
	}
	var changed []time.Time
	for _, c := range touched {
		moved, err := s.q.RecheckCycle(ctx, transferdb.RecheckCycleParams(c))
		if err != nil {
			return changed, fmt.Errorf("transfer: recheck cycle: %w", err)
		}
		if moved {
			changed = append(changed, c.BusinessDate.Time)
		}
	}
	return changed, nil
}

// WatchCycles closes each day at its cut-off, and again if it changes, until
// ctx ends. It opens every day's session itself, so that a day without a
// transfer is closed like any other.
func (s *Store) WatchCycles(ctx context.Context, calendar *Calendar, logger *slog.Logger, every time.Duration) {
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		if _, _, err := calendar.Open(ctx, time.Now()); err != nil && ctx.Err() == nil {
			logger.WarnContext(ctx, "open the day's rail session", "err", err)
		}
		closed, err := s.CloseDueCycles(ctx)
		if err != nil && ctx.Err() == nil {
			logger.WarnContext(ctx, "close settlement cycles", "err", err)
		}
		for _, day := range closed {
			logger.InfoContext(ctx, "settlement cycle closed at its cut-off",
				"business_date", day.Format(time.DateOnly))
		}
		days, err := s.RecheckCycles(ctx)
		if err != nil && ctx.Err() == nil {
			logger.WarnContext(ctx, "recheck settlement cycles", "err", err)
		}
		for _, day := range days {
			logger.WarnContext(ctx, "a closed settlement cycle changed and was closed again",
				"business_date", day.Format(time.DateOnly))
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Cycles lists settlement cycles closed at or after since, newest day first.
func (s *Store) Cycles(ctx context.Context, since time.Time, limit int32) ([]SettlementCycle, error) {
	rows, err := s.q.ListSettlementCycles(ctx, transferdb.ListSettlementCyclesParams{
		ClosedSince: pgtype.Timestamptz{Time: since, Valid: true}, RowLimit: limit,
	})
	if err != nil {
		return nil, fmt.Errorf("transfer: list cycles: %w", err)
	}
	out := make([]SettlementCycle, 0, len(rows))
	for _, r := range rows {
		out = append(out, cycleFromRow(r))
	}
	return out, nil
}

// RecordInboundApplied records an inbound credit and its event in one
// transaction: the credit a customer can see is the credit the events
// announce (Article VI).
func (s *Store) RecordInboundApplied(ctx context.Context, ins RailInstruction, railRef string) error {
	return pgx.BeginFunc(ctx, s.pool, func(db pgx.Tx) error {
		q := s.q.WithTx(db)
		if err := q.UpdateRailInstruction(ctx, transferdb.UpdateRailInstructionParams{
			ID: ins.ID, NewStatus: ins.Status, RailRef: nullableStr(railRef),
			Code: nullableStr(ins.deref(ins.Code)), Detail: nullableStr(ins.deref(ins.Detail)),
		}); err != nil {
			return err
		}
		env, err := events.New(events.Fact{
			Type: "wallet.credited", TenantID: Tenant, CorrelationID: "rail-" + ins.InstructionID,
			CausationID: ins.ID, PartitionKey: ins.AccountID,
			Data: map[string]any{
				"account_id": ins.AccountID, "amount_minor": ins.AmountMinor,
				"currency": ins.Currency, "operation_type": "fund-wallet",
				"rail_instruction_id": ins.InstructionID, "status": ins.Status,
			},
		})
		if err != nil {
			return err
		}
		payload, headers, err := env.Marshal()
		if err != nil {
			return err
		}
		err = q.InsertOutboxEvent(ctx, transferdb.InsertOutboxEventParams{
			ID: ulid.Make().String(), TenantID: Tenant, AggregateType: "rail",
			AggregateID: ins.InstructionID, EventType: env.Type,
			Payload: payload, Headers: headers,
		})
		return err
	})
}

func nullableStr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func (r RailInstruction) deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func sessionFromRow(r transferdb.RailSession) RailSession {
	return RailSession{
		ID: r.ID, BusinessDate: r.BusinessDate.Time, OpenedAt: r.OpenedAt.Time,
		CutoffAt: r.CutoffAt.Time, State: r.State,
	}
}

func instructionFromRow(r transferdb.RailInstruction) RailInstruction {
	return RailInstruction{
		ID: r.ID, SessionID: r.SessionID, Direction: r.Direction,
		InstructionID: r.InstructionID, ReferenceNumber: r.ReferenceNumber,
		AccountID: r.AccountID, DestinationAccount: r.DestinationAccount,
		AmountMinor: r.AmountMinor, Currency: r.Currency, Status: r.Status,
		RailRef: r.RailRef, Code: r.Code, Detail: r.Detail,
	}
}

// Cycle returns the recorded settlement cycle for a day, if one was closed.
func (s *Store) Cycle(ctx context.Context, day time.Time, currency string) (SettlementCycle, error) {
	row, err := s.q.GetSettlementCycle(ctx, transferdb.GetSettlementCycleParams{
		BusinessDate: pgtype.Date{Time: day, Valid: true},
		Currency:     currency,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return SettlementCycle{}, ErrNotFound
	}
	if err != nil {
		return SettlementCycle{}, fmt.Errorf("transfer: get settlement cycle: %w", err)
	}
	return cycleFromRow(row), nil
}

func cycleFromRow(r transferdb.SettlementCycle) SettlementCycle {
	return SettlementCycle{
		ID: r.ID, BusinessDate: r.BusinessDate.Time, Currency: r.Currency,
		InboundMinor: r.InboundMinor, OutboundMinor: r.OutboundMinor,
		NetPositionMinor: r.NetPositionMinor, ClosedAt: r.ClosedAt.Time,
	}
}
