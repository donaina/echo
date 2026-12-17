package transfer

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/donaina/echo/internal/transfer/rail"
)

// RailDestination is the saga's view of the switch. It performs name enquiry
// before money moves, sends the instruction, and turns the switch's answer
// into applied, rejected or unknown — with a duplicate code treated as
// probable-duplicate, not failure.
type RailDestination struct {
	rail   rail.Rail
	cal    *Calendar
	store  *Store
	bank   string
	logger *slog.Logger
}

// NewRailDestination returns a destination over the switch.
func NewRailDestination(r rail.Rail, cal *Calendar, store *Store, bank string, logger *slog.Logger) *RailDestination {
	return &RailDestination{rail: r, cal: cal, store: store, bank: bank, logger: logger}
}

// Credit sends one outbound instruction, after name enquiry, and sends it at
// most once. The instruction is recorded before it goes out, so a step that
// runs again finds the record and asks the switch what happened. It never
// decides afresh: a closed session or a failed name enquiry says nothing
// about money an earlier attempt may have moved.
func (d *RailDestination) Credit(ctx context.Context, req CreditRequest) (CreditResult, error) {
	sent, err := d.store.OutboundInstruction(ctx, req.Reference)
	switch {
	case err == nil:
		d.logger.WarnContext(ctx, "instruction may already be sent; asking the switch",
			"transfer", req.Reference, "session", sent.SessionID)
		return d.ask(ctx, sent)
	case !errors.Is(err, ErrNotFound):
		return CreditResult{}, notSent(err)
	}

	session, open, err := d.cal.Open(ctx, time.Now())
	if err != nil {
		return CreditResult{}, notSent(err)
	}
	if !open {
		return CreditResult{Status: Rejected, Code: "rail_closed",
			Detail: "the rail session is not open"}, nil
	}

	enquiry, err := d.rail.NameEnquiry(ctx, req.Destination, d.bank)
	if err != nil {
		return CreditResult{Status: Rejected, Code: "name_enquiry_failed",
			Detail: err.Error()}, nil
	}

	ins, created, err := d.recordIntent(ctx, session.ID, req)
	if err != nil {
		return CreditResult{}, notSent(err)
	}
	if !created {
		// Another worker got here first and may be sending it now.
		return CreditResult{Status: Unknown, Detail: "already sent by another attempt"}, nil
	}

	result, err := d.rail.Transfer(ctx, rail.Request{
		SessionID:          session.ID,
		InstructionID:      req.Reference,
		SourceAccount:      req.Source,
		DestinationAccount: req.Destination,
		DestinationBank:    d.bank,
		AmountMinor:        req.AmountMinor,
		Currency:           req.Currency,
		Narration:          "Transfer " + req.Reference,
		ReferenceNumber:    req.Reference,
		NameEnquiryRef:     enquiry.Name,
	})
	if err != nil {
		// A transport failure is unknown: the switch may have applied it.
		return CreditResult{Status: Unknown, Detail: err.Error()}, nil
	}
	return d.settle(ctx, ins, result)
}

// Enquiry resolves an unknown outcome. The switch's status query is the only
// trusted source; the platform never guesses.
func (d *RailDestination) Enquiry(ctx context.Context, reference string) (CreditResult, error) {
	sent, err := d.store.OutboundInstruction(ctx, reference)
	if err != nil {
		return CreditResult{}, err
	}
	return d.ask(ctx, sent)
}

// ask returns the recorded answer, or the switch's if there is none yet. It
// names the session the instruction went out in, not today's.
func (d *RailDestination) ask(ctx context.Context, ins RailInstruction) (CreditResult, error) {
	switch ins.Status {
	case "applied":
		return CreditResult{Status: Applied, RemoteRef: ins.deref(ins.RailRef)}, nil
	case "rejected":
		return CreditResult{Status: Rejected, Code: ins.deref(ins.Code), Detail: ins.deref(ins.Detail)}, nil
	}
	result, err := d.rail.StatusQuery(ctx, ins.SessionID, ins.InstructionID)
	if err != nil {
		return CreditResult{}, err
	}
	return d.settle(ctx, ins, result)
}

// settle records the switch's answer before anyone acts on it: settlement
// counts recorded answers, so one that cannot be recorded is asked for again.
func (d *RailDestination) settle(ctx context.Context, ins RailInstruction, result rail.Result) (CreditResult, error) {
	status := mapStatus(result)
	if err := d.store.UpdateInstruction(ctx, ins.ID, status.String(),
		result.RailRef, result.Code, result.Detail); err != nil {
		return CreditResult{}, fmt.Errorf("transfer: record the switch's answer: %w", err)
	}
	switch status {
	case Applied:
		return CreditResult{Status: Applied, RemoteRef: result.RailRef}, nil
	case Rejected:
		return CreditResult{Status: Rejected, Code: result.Code, Detail: result.Detail}, nil
	default:
		return CreditResult{Status: Unknown, Detail: result.Detail}, nil
	}
}

// mapStatus applies the code table. An unmapped code is Unknown; a duplicate
// rejection is a probable duplicate and goes to enquiry.
func mapStatus(result rail.Result) CreditStatus {
	switch result.Status {
	case rail.Applied:
		return Applied
	case rail.Rejected:
		if rail.IsProbableDuplicate(result.Code) {
			return Unknown
		}
		return Rejected
	default:
		return Unknown
	}
}

// recordIntent writes the instruction as unknown, which is what it is from
// the moment it may be sent. created is false when it was already there.
func (d *RailDestination) recordIntent(ctx context.Context, sessionID string, req CreditRequest) (ins RailInstruction, created bool, err error) {
	ins, duplicate, err := d.store.RecordInstruction(ctx, RailInstruction{
		ID: ulid.Make().String(), SessionID: sessionID, Direction: "outbound",
		InstructionID: req.Reference, ReferenceNumber: req.Reference,
		AccountID: req.Source, DestinationAccount: req.Destination,
		AmountMinor: req.AmountMinor, Currency: req.Currency, Status: Unknown.String(),
	})
	return ins, !duplicate, err
}
