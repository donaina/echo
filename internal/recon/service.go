// Package recon reconciles the platform's postings against the core's
// statement, opens a break for every disagreement, and records the life of
// each break. It owns no money and moves none: a break is resolved with
// evidence, never with a ledger edit.
package recon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/oklog/ulid/v2"

	apperr "github.com/donaina/echo/internal/platform/errors"
)

// Break kinds, as the stage document names them.
const (
	MissingInCore     = "missing-in-core"
	MissingInPayments = "missing-in-payments"
	AmountMismatch    = "amount-mismatch"
	DuplicateInCore   = "duplicate-in-core"
	// PostingRejected is money the ledger has and the core refused.
	PostingRejected = "posting-rejected"
	// UnknownStale is a posting whose answer from the core the platform has not
	// recorded by the end of its business date.
	UnknownStale = "unknown-stale"
)

var (
	errNoRun   = apperr.New(apperr.NotFound, "no such run")
	errNoBreak = apperr.New(apperr.BreakNotFound, "no such break")
)

// Service runs reconciliations and drives breaks.
type Service struct {
	store      *Store
	payments   Payments
	statement  Statement
	railCycle  RailCycleSource // nil until the rail is configured
	railLedger RailLedger
	now        func() time.Time
}

// WithRail adds the rail's two sides: the cycle the transfer service recorded
// and the ledger's rail settlement account.
func (s *Service) WithRail(cycle RailCycleSource, ledger RailLedger) *Service {
	s.railCycle = cycle
	s.railLedger = ledger
	return s
}

// NewService returns a Service.
func NewService(store *Store, payments Payments, statement Statement) *Service {
	return &Service{store: store, payments: payments, statement: statement, now: time.Now}
}

// RunOptions is one reconciliation.
type RunOptions struct {
	Kind         string
	BusinessDate time.Time
	Currency     string
	// MinAmount filters both sides to high-value movements; zero reconciles
	// everything.
	MinAmount int64
}

// Run reconciles one business date and opens a break for each disagreement.
func (s *Service) Run(ctx context.Context, opts RunOptions) (Run, error) {
	if opts.Kind == "" {
		opts.Kind = "core-daily"
	}
	run, err := s.store.StartRun(ctx, opts)
	if err != nil {
		return Run{}, err
	}

	payments, err := s.payments.Between(ctx, opts.BusinessDate, opts.BusinessDate, opts.Currency)
	if err != nil {
		_ = s.store.FailRun(ctx, run.ID, err.Error())
		return Run{}, err
	}
	core, err := s.statement.Day(ctx, opts.BusinessDate, opts.Currency)
	if err != nil {
		_ = s.store.FailRun(ctx, run.ID, err.Error())
		return Run{}, err
	}

	// A break the run could not record is a disagreement nobody will see, so
	// the first such failure fails the run.
	var breakErr error
	open := func(kind, severity string, p Payment, note string) {
		if err := s.openBreak(ctx, run.ID, kind, severity, p, note); err != nil && breakErr == nil {
			breakErr = err
		}
	}
	stale := opts.BusinessDate.Before(time.Now().UTC().Truncate(24 * time.Hour))

	// Match on the reference number first: it is the key the core stores and
	// the platform generated once.
	coreByRef := make(map[string][]CoreEntry, len(core))
	for _, e := range core {
		coreByRef[e.ReferenceNumber] = append(coreByRef[e.ReferenceNumber], e)
	}
	below := func(amount int64) bool { return opts.MinAmount > 0 && amount < opts.MinAmount }

	var matched, missingInCore, missingInPayments, mismatched, duplicateCount, rejected, unanswered int
	known := make(map[string]bool, len(payments))
	for _, p := range payments {
		if known[p.ReferenceNumber] {
			if !below(p.AmountMinor) {
				duplicateCount++
				open(DuplicateInCore, "critical", p, "the platform posted the reference twice")
			}
			continue
		}
		known[p.ReferenceNumber] = true
		if p.Status == "canceled" {
			continue // never sent: a booking for it is one the platform does not have
		}
		// Whatever the core booked for a posting is explained by it, even
		// before the platform has recorded the core's answer.
		entries := coreByRef[p.ReferenceNumber]
		delete(coreByRef, p.ReferenceNumber)

		posted := p.Status == "posted" || p.Status == "resolved-posted"
		small := below(p.AmountMinor) && (len(entries) == 0 || below(entries[0].AmountMinor))
		switch {
		case p.Status == "rejected" || p.Status == "resolved-rejected":
			// Critical whatever its amount: the ledger has money the core
			// refused. The account was frozen when the core said so.
			rejected++
			note := "the core refused this posting"
			if len(entries) > 0 {
				note = "the core refused this posting, yet its statement has it"
			}
			open(PostingRejected, "critical", p, note)
		case len(entries) > 1 && !small:
			duplicateCount++
			open(DuplicateInCore, "critical", p,
				fmt.Sprintf("the core booked %d times", len(entries)))
		case len(entries) == 1 && entries[0].AmountMinor != p.AmountMinor && !small:
			mismatched++
			open(AmountMismatch, "critical", p,
				fmt.Sprintf("payments %d, core %d", p.AmountMinor, entries[0].AmountMinor))
		case !posted && stale && len(entries) > 0:
			unanswered++
			open(UnknownStale, "high", p, "the core has it; the platform has not recorded the answer")
		case p.Status == "unknown" && stale:
			// By a past business date the enquiries have had their chance.
			unanswered++
			open(UnknownStale, "high", p, "the core has not answered this posting")
		case !posted || small:
			// Still being sent or asked about, or not this run's business.
		case len(entries) == 0:
			missingInCore++
			open(MissingInCore, "high", p, "payments has it; the core does not")
		default:
			matched++
		}
	}

	for ref, entries := range coreByRef {
		entries = slices.DeleteFunc(entries, func(e CoreEntry) bool { return below(e.AmountMinor) })
		if coreByRef[ref] = entries; len(entries) == 0 {
			delete(coreByRef, ref)
		}
	}
	if len(coreByRef) > 0 {
		// A posting made after the first read can be on the statement, which
		// was read later. Look again before calling its booking unexplained.
		latest, err := s.payments.Between(ctx, opts.BusinessDate, opts.BusinessDate, opts.Currency)
		if err != nil {
			_ = s.store.FailRun(ctx, run.ID, err.Error())
			return Run{}, err
		}
		for _, p := range latest {
			if !known[p.ReferenceNumber] {
				delete(coreByRef, p.ReferenceNumber)
			}
		}
	}
	for ref, entries := range coreByRef {
		for _, e := range entries {
			missingInPayments++
			open(MissingInPayments, "high",
				Payment{ReferenceNumber: ref, AmountMinor: e.AmountMinor, Currency: e.Currency},
				"the core has it; the platform does not")
		}
	}
	unexplained := missingInCore + missingInPayments + mismatched + duplicateCount + rejected + unanswered
	if breakErr != nil {
		_ = s.store.FailRun(ctx, run.ID, breakErr.Error())
		return Run{}, breakErr
	}

	summary, _ := json.Marshal(map[string]any{
		"payments": payments, "core": core, "mismatched": mismatched,
		"duplicates": duplicateCount, "rejected": rejected, "unknown_stale": unanswered,
	})
	if err := s.store.FinishRun(ctx, run, Result{
		Matched: matched, UnmatchedPayments: missingInCore,
		UnmatchedCore: missingInPayments, Unexplained: unexplained, Summary: summary,
	}); err != nil {
		return Run{}, err
	}
	run.Status = "succeeded"
	run.Matched = int32(matched)
	run.UnmatchedPayments = int32(missingInCore)
	run.UnmatchedCore = int32(missingInPayments)
	run.Unexplained = int32(unexplained)
	return run, nil
}

// openBreak records a disagreement, at most once while one is open.
func (s *Service) openBreak(ctx context.Context, runID, kind, severity string, p Payment, note string) error {
	return s.store.OpenBreak(ctx, Break{
		ID: ulid.Make().String(), RunID: runID, Kind: kind, Severity: severity,
		AccountRef: p.AccountID, ReferenceNumber: p.ReferenceNumber,
		AmountMinor: p.AmountMinor, Currency: p.Currency, Note: note,
	})
}

// RunRail reconciles the day's rail settlement: what the switch said it moved,
// against what the ledger moved on the rail settlement account. A difference
// is critical: money has changed hands at the switch and the books disagree.
func (s *Service) RunRail(ctx context.Context, opts RunOptions) (Run, error) {
	if s.railCycle == nil || s.railLedger == nil {
		return Run{}, fmt.Errorf("the rail is not configured for reconciliation")
	}
	if opts.Kind == "" {
		opts.Kind = "rail-daily"
	}
	run, err := s.store.StartRun(ctx, opts)
	if err != nil {
		return Run{}, err
	}

	cycle, err := s.railCycle.Cycle(ctx, opts.BusinessDate, opts.Currency)
	if err != nil {
		_ = s.store.FailRun(ctx, run.ID, err.Error())
		return Run{}, fmt.Errorf("recon: no closed settlement cycle: %w", err)
	}
	ledgerNet, err := s.railLedger.RailNet(ctx, opts.BusinessDate, opts.Currency)
	if err != nil {
		_ = s.store.FailRun(ctx, run.ID, err.Error())
		return Run{}, err
	}

	// The rail settlement account is a liability: an inbound credit moves the
	// ledger net negative by the amount the switch now holds for us. The
	// switch's net position is the receivable, so it should equal the
	// negative of the ledger movement.
	matched, unexplained := 0, 0
	if cycle.NetPositionMinor == -ledgerNet {
		matched = 1
	} else {
		unexplained = 1
		if err := s.store.OpenBreak(ctx, Break{
			ID: newID(), RunID: run.ID, Kind: RailSettlementMismatch, Severity: "critical",
			ReferenceNumber: "cycle-" + opts.BusinessDate.Format("2006-01-02"),
			AmountMinor:     cycle.NetPositionMinor + ledgerNet,
			Currency:        opts.Currency,
			Note: fmt.Sprintf("the switch recorded %d; the ledger moved %d",
				cycle.NetPositionMinor, ledgerNet),
		}); err != nil {
			_ = s.store.FailRun(ctx, run.ID, err.Error())
			return Run{}, err
		}
	}

	summary, _ := json.Marshal(map[string]any{
		"cycle_net_minor": cycle.NetPositionMinor, "ledger_net_minor": ledgerNet,
		"cycle_closed_at": closingTime(cycle),
	})
	if err := s.store.FinishRun(ctx, run, Result{
		Matched: matched, Unexplained: unexplained, Summary: summary,
	}); err != nil {
		return Run{}, err
	}
	run.Status = "succeeded"
	run.Matched = int32(matched)
	run.Unexplained = int32(unexplained)
	return run, nil
}

// How far back RecheckRail looks for closed cycles, and how long it leaves one
// alone: a payment that changed the day may still be reaching the ledger.
const (
	recheckWindow = 7 * 24 * time.Hour
	recheckDelay  = 5 * time.Minute
)

// RecheckRail reconciles every past day whose cycle was closed, or closed
// again, since its last successful run, and returns how many it ran. A day
// that fails does not stop the others and is tried again next time.
func (s *Service) RecheckRail(ctx context.Context, currency string) (int, error) {
	if s.railCycle == nil {
		return 0, fmt.Errorf("the rail is not configured for reconciliation")
	}
	now := s.now().UTC()
	cycles, err := s.railCycle.ClosedSince(ctx, now.Add(-recheckWindow))
	if err != nil {
		return 0, err
	}
	ran := 0
	var failed []error
	for _, c := range cycles {
		if c.Currency != currency || c.ClosedAt.IsZero() || c.ClosedAt.After(now.Add(-recheckDelay)) ||
			!c.BusinessDate.Before(now.Truncate(24*time.Hour)) {
			continue
		}
		last, err := s.store.LastRailCycle(ctx, c.BusinessDate, currency)
		if err == nil && last != closingTime(c) {
			ran++
			_, err = s.RunRail(ctx, RunOptions{BusinessDate: c.BusinessDate, Currency: currency})
		}
		if err != nil {
			failed = append(failed, fmt.Errorf("%s: %w", c.BusinessDate.Format(time.DateOnly), err))
		}
	}
	return ran, errors.Join(failed...)
}

// closingTime identifies the version of a cycle a run compared.
func closingTime(c Cycle) string { return c.ClosedAt.UTC().Format(time.RFC3339Nano) }

// Assign hands a break to a person.
func (s *Service) Assign(ctx context.Context, id, actor, assignee string) (Break, error) {
	if assignee == "" {
		return Break{}, apperr.New(apperr.ValidationFailed, "an assignee is required")
	}
	return s.store.Assign(ctx, id, actor, assignee)
}

// Resolve closes a break with evidence. Resolution is an attributed act: the
// actor, the note and the evidence are the proof.
func (s *Service) Resolve(ctx context.Context, id, actor, note string, evidence map[string]any) (Break, error) {
	if note == "" {
		return Break{}, apperr.New(apperr.ValidationFailed, "a note is required to resolve a break")
	}
	if len(evidence) == 0 {
		return Break{}, apperr.New(apperr.ValidationFailed, "evidence is required to resolve a break")
	}
	return s.store.Resolve(ctx, id, actor, note, evidence)
}

// Note appends to a break's case file without changing its status.
func (s *Service) Note(ctx context.Context, id, actor, note string) error {
	if note == "" {
		return apperr.New(apperr.ValidationFailed, "a note is required")
	}
	return s.store.Note(ctx, id, actor, note)
}
