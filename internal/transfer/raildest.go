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

// RailDestination is the saga's view of the switch. It screens a transfer
// before money moves (the session is open, name enquiry answers), sends the
// instruction, and turns the switch's answer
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

// Screen refuses a transfer the switch would refuse for a reason known before
// any money moves: the session is closed, or name enquiry does not answer for
// the account. An enquiry that fails for any reason, a timeout included,
// refuses it; nothing has moved, so nothing is unknown. The answer is kept
// for the instruction's lifetime.
func (d *RailDestination) Screen(ctx context.Context, req CreditRequest) error {
	_, open, err := d.cal.Open(ctx, time.Now())
	if err != nil {
		return err
	}
	if !open {
		return &Rejection{Code: "rail_closed", Detail: "the rail session is not open"}
	}
	switch _, err := d.store.NameEnquiry(ctx, req.Reference); {
	case err == nil:
		return nil
	case !errors.Is(err, ErrNotFound):
		return err
	}
	enquiry, err := d.rail.NameEnquiry(ctx, req.Destination, d.bank)
	if err != nil {
		return &Rejection{Code: "name_enquiry_failed", Detail: err.Error()}
	}
	return d.store.SaveNameEnquiry(ctx, req.Reference, enquiry.Ref)
}

// Credit sends one outbound instruction, named by its screened enquiry, and
// sends it at most once. The instruction is recorded before it goes out, so a step that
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

	enquiryRef, err := d.store.NameEnquiry(ctx, req.Reference)
	if errors.Is(err, ErrNotFound) {
		// Screened before this check existed. Nothing is recorded, so
		// nothing was sent: refusing it here is still safe.
		enquiry, eerr := d.rail.NameEnquiry(ctx, req.Destination, d.bank)
		if eerr != nil {
			return CreditResult{Status: Rejected, Code: "name_enquiry_failed",
				Detail: eerr.Error()}, nil
		}
		enquiryRef, err = enquiry.Ref, nil
	}
	if err != nil {
		return CreditResult{}, notSent(err)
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
		NameEnquiryRef:     enquiryRef,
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
	if errors.Is(err, ErrNotFound) {
		// Parked before instructions were recorded ahead of the send: it may
		// have gone out, in a session nobody wrote down. There is nothing to
		// ask the switch, and nothing to refund on. It waits for an operator.
		return CreditResult{}, errors.New("no outbound instruction recorded for this transfer; " +
			"it may have been sent, so an operator must ask the switch")
	}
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
		return d.applied(ctx, ins, ins.deref(ins.RailRef))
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
		return d.applied(ctx, ins, result.RailRef)
	case Rejected:
		return CreditResult{Status: Rejected, Code: result.Code, Detail: result.Detail}, nil
	default:
		return CreditResult{Status: Unknown, Detail: result.Detail}, nil
	}
}

// applied is the switch's yes, with the business date of the session the
// instruction went out in: the day the switch settles it.
func (d *RailDestination) applied(ctx context.Context, ins RailInstruction, ref string) (CreditResult, error) {
	session, err := d.store.Session(ctx, ins.SessionID)
	if err != nil {
		return CreditResult{}, err
	}
	return CreditResult{Status: Applied, RemoteRef: ref, ValueDate: session.BusinessDate}, nil
}

// mapStatus applies the code table. The switch's code decides, not the
// adapter's reading of it: a status the code does not back is Unknown, and so
// is an unmapped code, a refusal with no code, and a duplicate. Unknown goes
// to the status query; only a refusal the table confirms is refunded.
func mapStatus(result rail.Result) CreditStatus {
	if result.Code != "" {
		if rail.Code(result.Code) != result.Status {
			return Unknown
		}
	} else if result.Status == rail.Rejected {
		return Unknown
	}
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
