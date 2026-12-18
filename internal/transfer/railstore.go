package transfer

import (
	"context"
	"errors"
	"fmt"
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

// SettlementCycle is the net position with the switch for a day.
type SettlementCycle struct {
	ID               string
	BusinessDate     time.Time
	Currency         string
	InboundMinor     int64
	OutboundMinor    int64
	NetPositionMinor int64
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

// InstructionsForDay returns a day's instructions in a currency.
func (s *Store) InstructionsForDay(ctx context.Context, day time.Time, currency string) ([]RailInstruction, error) {
	rows, err := s.q.RailInstructionsForDay(ctx, transferdb.RailInstructionsForDayParams{
		BusinessDate: pgtype.Date{Time: day, Valid: true},
		Currency:     currency,
	})
	if err != nil {
		return nil, fmt.Errorf("transfer: rail instructions for day: %w", err)
	}
	out := make([]RailInstruction, 0, len(rows))
	for _, r := range rows {
		out = append(out, instructionFromRow(r))
	}
	return out, nil
}

// SettleCycle closes the day's position from the instructions that moved
// money: what the switch says it will settle, computed from what it said it
// did. An inbound credit held in suspense moved money too: the switch
// delivered it, and only the account it landed in differs.
func (s *Store) SettleCycle(ctx context.Context, day time.Time, currency string) (SettlementCycle, error) {
	instructions, err := s.InstructionsForDay(ctx, day, currency)
	if err != nil {
		return SettlementCycle{}, err
	}
	var inbound, outbound int64
	for _, ins := range instructions {
		if !settles(ins) {
			continue
		}
		if ins.Direction == "inbound" {
			inbound += ins.AmountMinor
		} else {
			outbound += ins.AmountMinor
		}
	}
	row, err := s.q.UpsertSettlementCycle(ctx, transferdb.UpsertSettlementCycleParams{
		ID:               ulid.Make().String(),
		BusinessDate:     pgtype.Date{Time: day, Valid: true},
		Currency:         currency,
		InboundMinor:     inbound,
		OutboundMinor:    outbound,
		NetPositionMinor: inbound - outbound,
	})
	if err != nil {
		return SettlementCycle{}, fmt.Errorf("transfer: settle cycle: %w", err)
	}
	return SettlementCycle{
		ID: row.ID, BusinessDate: row.BusinessDate.Time, Currency: row.Currency,
		InboundMinor: row.InboundMinor, OutboundMinor: row.OutboundMinor,
		NetPositionMinor: row.NetPositionMinor,
	}, nil
}

// Cycles lists recent settlement cycles.
func (s *Store) Cycles(ctx context.Context, limit int32) ([]SettlementCycle, error) {
	rows, err := s.q.ListSettlementCycles(ctx, limit)
	if err != nil {
		return nil, fmt.Errorf("transfer: list cycles: %w", err)
	}
	out := make([]SettlementCycle, 0, len(rows))
	for _, r := range rows {
		out = append(out, SettlementCycle{
			ID: r.ID, BusinessDate: r.BusinessDate.Time, Currency: r.Currency,
			InboundMinor: r.InboundMinor, OutboundMinor: r.OutboundMinor,
			NetPositionMinor: r.NetPositionMinor,
		})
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

// settles reports whether an instruction is in the switch's settlement total.
func settles(ins RailInstruction) bool {
	return ins.Status == "applied" || ins.Direction == "inbound" && ins.Status == "suspense"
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
	return SettlementCycle{
		ID: row.ID, BusinessDate: row.BusinessDate.Time, Currency: row.Currency,
		InboundMinor: row.InboundMinor, OutboundMinor: row.OutboundMinor,
		NetPositionMinor: row.NetPositionMinor,
	}, nil
}
