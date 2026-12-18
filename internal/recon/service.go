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
	"time"

	"github.com/oklog/ulid/v2"
)

// Break kinds, as the stage document names them.
const (
	MissingInCore     = "missing-in-core"
	MissingInPayments = "missing-in-payments"
	AmountMismatch    = "amount-mismatch"
	DuplicateInCore   = "duplicate-in-core"
	// PostingRejected is money the ledger has and the core refused.
	PostingRejected = "posting-rejected"
	// UnknownStale is a posting the core has not answered by the end of its
	// business date.
	UnknownStale = "unknown-stale"
)

// ErrNotFound is a break or run nobody has.
var ErrNotFound = errors.New("not found")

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
	// MinAmount filters to high-value movements; zero reconciles everything.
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
	byRef := make(map[string]Payment, len(payments))
	var duplicates []Payment
	var rejected, unanswered int
	for _, p := range payments {
		switch p.Status {
		case "posted", "resolved-posted":
		case "rejected", "resolved-rejected":
			// Critical whatever its amount: the ledger has money the core
			// refused. The account was frozen when the core said so.
			rejected++
			open(PostingRejected, "critical", p, "the core refused this posting")
			continue
		case "unknown":
			// Still being asked about today; by a past business date the
			// enquiries have had their chance.
			if stale {
				unanswered++
				open(UnknownStale, "high", p, "the core has not answered this posting")
			}
			continue
		default:
			continue // pending or blocked: not yet sent to the core
		}
		if opts.MinAmount > 0 && p.AmountMinor < opts.MinAmount {
			continue
		}
		if _, seen := byRef[p.ReferenceNumber]; seen {
			duplicates = append(duplicates, p)
			continue
		}
		byRef[p.ReferenceNumber] = p
	}
	coreByRef := make(map[string][]CoreEntry, len(core))
	for _, e := range core {
		coreByRef[e.ReferenceNumber] = append(coreByRef[e.ReferenceNumber], e)
	}

	var matched, missingInCore, missingInPayments, mismatched, duplicateCount int
	unexplained := rejected + unanswered
	for ref, p := range byRef {
		entries, ok := coreByRef[ref]
		switch {
		case !ok:
			missingInCore++
			unexplained++
			open(MissingInCore, "high", p, "payments has it; the core does not")
		case len(entries) > 1:
			duplicateCount++
			unexplained++
			open(DuplicateInCore, "critical", p,
				fmt.Sprintf("the core booked %d times", len(entries)))
		case entries[0].AmountMinor != p.AmountMinor:
			mismatched++
			unexplained++
			open(AmountMismatch, "critical", p,
				fmt.Sprintf("payments %d, core %d", p.AmountMinor, entries[0].AmountMinor))
		default:
			matched++
		}
		delete(coreByRef, ref)
	}
	for _, dup := range duplicates {
		unexplained++
		open(DuplicateInCore, "critical", dup, "the platform posted the reference twice")
	}
	for ref, entries := range coreByRef {
		for _, e := range entries {
			missingInPayments++
			unexplained++
			open(MissingInPayments, "high",
				Payment{ReferenceNumber: ref, AmountMinor: e.AmountMinor, Currency: e.Currency},
				"the core has it; the platform does not")
		}
	}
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

// Assign hands a break to a person.
func (s *Service) Assign(ctx context.Context, id, actor, assignee string) (Break, error) {
	if assignee == "" {
		return Break{}, fmt.Errorf("an assignee is required")
	}
	b, err := s.store.Assign(ctx, id, actor, assignee)
	if err != nil {
		return Break{}, err
	}
	return b, nil
}

// Resolve closes a break with evidence. Resolution is an attributed act: the
// actor, the note and the evidence are the proof.
func (s *Service) Resolve(ctx context.Context, id, actor, note string, evidence map[string]any) (Break, error) {
	if note == "" {
		return Break{}, fmt.Errorf("a note is required to resolve a break")
	}
	if len(evidence) == 0 {
		return Break{}, fmt.Errorf("evidence is required to resolve a break")
	}
	b, err := s.store.Resolve(ctx, id, actor, note, evidence)
	if err != nil {
		return Break{}, err
	}
	return b, nil
}

// Note appends to a break's case file without changing its status.
func (s *Service) Note(ctx context.Context, id, actor, note string) error {
	if note == "" {
		return fmt.Errorf("a note is required")
	}
	return s.store.Note(ctx, id, actor, note)
}
