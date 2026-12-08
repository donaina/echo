package transfer

import (
	"context"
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

// Credit sends one outbound instruction, after name enquiry.
func (d *RailDestination) Credit(ctx context.Context, req CreditRequest) (CreditResult, error) {
	session, open, err := d.cal.Open(ctx, time.Now())
	if err != nil {
		return CreditResult{}, err
	}
	if !open {
		// Not sent: the instruction waits for the next session.
		return CreditResult{Status: Rejected, Code: "rail_closed",
			Detail: "the rail session is not open"}, nil
	}

	enquiry, err := d.rail.NameEnquiry(ctx, req.Destination, d.bank)
	if err != nil {
		return CreditResult{Status: Rejected, Code: "name_enquiry_failed",
			Detail: err.Error()}, nil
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

	status := mapStatus(result)
	d.record(ctx, session.ID, req, status, result)
	switch status {
	case Applied:
		return CreditResult{Status: Applied, RemoteRef: result.RailRef}, nil
	case Rejected:
		return CreditResult{Status: Rejected, Code: result.Code, Detail: result.Detail}, nil
	default:
		return CreditResult{Status: Unknown, Detail: result.Detail}, nil
	}
}

// Enquiry resolves an unknown outcome. The switch's status query is the only
// trusted source; the platform never guesses.
func (d *RailDestination) Enquiry(ctx context.Context, reference string) (CreditResult, error) {
	session, _, err := d.cal.Open(ctx, time.Now())
	if err != nil {
		return CreditResult{}, err
	}
	result, err := d.rail.StatusQuery(ctx, session.ID, reference)
	if err != nil {
		return CreditResult{}, err
	}
	switch mapStatus(result) {
	case Applied:
		return CreditResult{Status: Applied, RemoteRef: result.RailRef}, nil
	case Rejected:
		return CreditResult{Status: Rejected, Code: result.Code, Detail: result.Detail}, nil
	default:
		return CreditResult{Status: Unknown}, nil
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

// record keeps the instruction for settlement and reconciliation. Recording
// is idempotent by the rail identity, so a retried step updates rather than
// duplicates.
func (d *RailDestination) record(ctx context.Context, sessionID string, req CreditRequest, status CreditStatus, result rail.Result) {
	state := "unknown"
	switch status {
	case Applied:
		state = "applied"
	case Rejected:
		state = "rejected"
	}
	ins := RailInstruction{
		ID: ulid.Make().String(), SessionID: sessionID, Direction: "outbound",
		InstructionID: req.Reference, ReferenceNumber: req.Reference,
		AccountID: req.Source, DestinationAccount: req.Destination,
		AmountMinor: req.AmountMinor, Currency: req.Currency, Status: state,
	}
	existing, dup, err := d.store.RecordInstruction(ctx, ins)
	if err != nil {
		d.logger.ErrorContext(ctx, "record outbound instruction", "err", err)
		return
	}
	if dup && existing.Status == state {
		return
	}
	if err := d.store.UpdateInstruction(ctx, existingOr(dup, existing, ins).ID, state,
		result.RailRef, result.Code, result.Detail); err != nil {
		d.logger.ErrorContext(ctx, "update outbound instruction", "err", err)
	}
}

func existingOr(dup bool, existing, ins RailInstruction) RailInstruction {
	if dup {
		return existing
	}
	return ins
}
