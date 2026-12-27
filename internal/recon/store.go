package recon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/oklog/ulid/v2"

	apperr "github.com/donaina/echo/internal/platform/errors"
	"github.com/donaina/echo/internal/recon/recondb"
)

// Run is one reconciliation.
type Run struct {
	ID                string
	Kind              string
	BusinessDate      time.Time
	Currency          string
	Status            string
	StartedAt         time.Time
	FinishedAt        *time.Time
	Matched           int32
	UnmatchedPayments int32
	UnmatchedCore     int32
	Unexplained       int32
	Summary           []byte
}

// Result is what a finished run found.
type Result struct {
	Matched           int
	UnmatchedPayments int
	UnmatchedCore     int
	Unexplained       int
	Summary           []byte
}

// Break is one disagreement between the platform and the core.
type Break struct {
	ID              string
	RunID           string
	Kind            string
	Severity        string
	AccountRef      string
	ReferenceNumber string
	AmountMinor     int64
	Currency        string
	Status          string
	AssignedTo      *string
	OpenedAt        time.Time
	ResolvedAt      *time.Time
	Evidence        []byte
	Note            string
}

// Store is recon's own database.
type Store struct {
	pool *pgxpool.Pool
	q    *recondb.Queries
}

// NewStore returns a Store over pool.
func NewStore(pool *pgxpool.Pool) *Store {
	return &Store{pool: pool, q: recondb.New(pool)}
}

// StartRun opens a run record.
func (s *Store) StartRun(ctx context.Context, opts RunOptions) (Run, error) {
	row, err := s.q.CreateRun(ctx, recondb.CreateRunParams{
		ID:           newID(),
		Kind:         opts.Kind,
		BusinessDate: pgtype.Date{Time: opts.BusinessDate, Valid: true},
		Currency:     opts.Currency,
	})
	if err != nil {
		return Run{}, fmt.Errorf("recon: start run: %w", err)
	}
	return runFromRow(row), nil
}

// FinishRun records what the run found.
func (s *Store) FinishRun(ctx context.Context, run Run, r Result) error {
	return s.q.FinishRun(ctx, recondb.FinishRunParams{
		ID: run.ID, Status: "succeeded",
		Matched: int32(r.Matched), UnmatchedPayments: int32(r.UnmatchedPayments),
		UnmatchedCore: int32(r.UnmatchedCore), Unexplained: int32(r.Unexplained),
		Summary: r.Summary,
	})
}

// FailRun records that the run could not complete.
func (s *Store) FailRun(ctx context.Context, id, cause string) error {
	summary, _ := json.Marshal(map[string]string{"error": cause})
	return s.q.FinishRun(ctx, recondb.FinishRunParams{
		ID: id, Status: "failed", Summary: summary,
	})
}

// LastRailCycle returns the closing time of the cycle the day's last successful
// rail run compared, or empty if there was none.
func (s *Store) LastRailCycle(ctx context.Context, day time.Time, currency string) (string, error) {
	at, err := s.q.LastRailCycle(ctx, recondb.LastRailCycleParams{
		BusinessDate: pgtype.Date{Time: day, Valid: true}, Currency: currency,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("recon: last rail run: %w", err)
	}
	return at, nil
}

// daysWithoutRun returns the past business dates whose daily run of this kind is
// due at now and has not succeeded, newest first.
func (s *Store) daysWithoutRun(ctx context.Context, kind, currency string, hour int, now time.Time) ([]recondb.DaysWithoutRunRow, error) {
	days, err := s.q.DaysWithoutRun(ctx, recondb.DaysWithoutRunParams{
		Kind: kind, Currency: currency, DailyHour: int32(hour),
		AsOf: pgtype.Timestamptz{Time: now, Valid: true},
	})
	if err != nil {
		return nil, fmt.Errorf("recon: days without a run: %w", err)
	}
	return days, nil
}

// Runs lists recent runs.
func (s *Store) Runs(ctx context.Context, limit int32) ([]Run, error) {
	rows, err := s.q.ListRuns(ctx, limit)
	if err != nil {
		return nil, fmt.Errorf("recon: list runs: %w", err)
	}
	out := make([]Run, 0, len(rows))
	for _, r := range rows {
		out = append(out, runFromRow(r))
	}
	return out, nil
}

// Run returns one run.
func (s *Store) Run(ctx context.Context, id string) (Run, error) {
	row, err := s.q.GetRun(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return Run{}, errNoRun
	}
	if err != nil {
		return Run{}, fmt.Errorf("recon: get run: %w", err)
	}
	return runFromRow(row), nil
}

// OpenBreak records a disagreement and the first row of its history together, at
// most once while one is open.
func (s *Store) OpenBreak(ctx context.Context, b Break) error {
	err := pgx.BeginFunc(ctx, s.pool, func(db pgx.Tx) error {
		q := s.q.WithTx(db)
		n, err := q.OpenBreak(ctx, recondb.OpenBreakParams{
			ID: b.ID, RunID: b.RunID, Kind: b.Kind, Severity: b.Severity,
			AccountRef: b.AccountRef, ReferenceNumber: b.ReferenceNumber,
			AmountMinor: b.AmountMinor, Currency: b.Currency,
		})
		if err != nil || n == 0 {
			return err
		}
		return q.AddBreakEvent(ctx, recondb.AddBreakEventParams{
			ID: newID(), BreakID: b.ID, Actor: "recon", FromStatus: "", ToStatus: "open",
			Note: b.Note, Evidence: []byte(`{}`),
		})
	})
	if err != nil {
		return fmt.Errorf("recon: open break: %w", err)
	}
	return nil
}

// Breaks lists breaks, optionally filtered.
func (s *Store) Breaks(ctx context.Context, status, severity string, limit int32) ([]Break, error) {
	rows, err := s.q.ListBreaks(ctx, recondb.ListBreaksParams{
		Status: status, Severity: severity, RowLimit: limit,
	})
	if err != nil {
		return nil, fmt.Errorf("recon: list breaks: %w", err)
	}
	out := make([]Break, 0, len(rows))
	for _, r := range rows {
		out = append(out, breakFromRow(r))
	}
	return out, nil
}

// Break returns one break.
func (s *Store) Break(ctx context.Context, id string) (Break, error) {
	row, err := s.q.GetBreak(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return Break{}, errNoBreak
	}
	if err != nil {
		return Break{}, fmt.Errorf("recon: get break: %w", err)
	}
	return breakFromRow(row), nil
}

// onBreak runs fn in one transaction holding the break's row lock, so a change
// and its history commit together and follow on from the change before.
func (s *Store) onBreak(ctx context.Context, id string, fn func(q *recondb.Queries, status string) error) error {
	return pgx.BeginFunc(ctx, s.pool, func(db pgx.Tx) error {
		q := s.q.WithTx(db)
		status, err := q.LockBreak(ctx, id)
		if errors.Is(err, pgx.ErrNoRows) {
			return errNoBreak
		}
		if err != nil {
			return err
		}
		return fn(q, status)
	})
}

// Assign hands a break to a person and records the transition.
func (s *Store) Assign(ctx context.Context, id, actor, assignee string) (Break, error) {
	var row recondb.Break
	err := s.onBreak(ctx, id, func(q *recondb.Queries, status string) error {
		if status != "open" {
			return apperr.New(apperr.BreakInvalidTransition, "the break is "+status+", not open")
		}
		var err error
		if row, err = q.AssignBreak(ctx, recondb.AssignBreakParams{ID: id, AssignedTo: &assignee}); err != nil {
			return err
		}
		return q.AddBreakEvent(ctx, recondb.AddBreakEventParams{
			ID: newID(), BreakID: id, Actor: actor, FromStatus: status, ToStatus: "assigned",
			Note: "assigned to " + assignee, Evidence: []byte(`{}`),
		})
	})
	if err != nil {
		return Break{}, fmt.Errorf("recon: assign: %w", err)
	}
	return breakFromRow(row), nil
}

// Resolve closes a break with evidence and records the transition.
func (s *Store) Resolve(ctx context.Context, id, actor, note string, evidence map[string]any) (Break, error) {
	evidenceJSON, err := json.Marshal(evidence)
	if err != nil {
		return Break{}, err
	}
	var row recondb.Break
	err = s.onBreak(ctx, id, func(q *recondb.Queries, status string) error {
		if status == "resolved" {
			return apperr.New(apperr.BreakInvalidTransition, "the break is already resolved")
		}
		var err error
		if row, err = q.ResolveBreak(ctx, recondb.ResolveBreakParams{ID: id, Evidence: evidenceJSON}); err != nil {
			return err
		}
		return q.AddBreakEvent(ctx, recondb.AddBreakEventParams{
			ID: newID(), BreakID: id, Actor: actor, FromStatus: status, ToStatus: "resolved",
			Note: note, Evidence: evidenceJSON,
		})
	})
	if err != nil {
		return Break{}, fmt.Errorf("recon: resolve: %w", err)
	}
	return breakFromRow(row), nil
}

// Note appends to a break's case file.
func (s *Store) Note(ctx context.Context, id, actor, note string) error {
	err := s.onBreak(ctx, id, func(q *recondb.Queries, status string) error {
		return q.AddBreakEvent(ctx, recondb.AddBreakEventParams{
			ID: newID(), BreakID: id, Actor: actor, FromStatus: status, ToStatus: status,
			Note: note, Evidence: []byte(`{}`),
		})
	})
	if err != nil {
		return fmt.Errorf("recon: note: %w", err)
	}
	return nil
}

func runFromRow(r recondb.ReconRun) Run {
	out := Run{
		ID: r.ID, Kind: r.Kind, BusinessDate: r.BusinessDate.Time, Currency: r.Currency,
		Status: r.Status, StartedAt: r.StartedAt.Time, Matched: r.Matched,
		UnmatchedPayments: r.UnmatchedPayments, UnmatchedCore: r.UnmatchedCore,
		Unexplained: r.Unexplained, Summary: r.Summary,
	}
	if r.FinishedAt.Valid {
		out.FinishedAt = &r.FinishedAt.Time
	}
	return out
}

func breakFromRow(b recondb.Break) Break {
	out := Break{
		ID: b.ID, RunID: b.RunID, Kind: b.Kind, Severity: b.Severity,
		AccountRef: b.AccountRef, ReferenceNumber: b.ReferenceNumber,
		AmountMinor: b.AmountMinor, Currency: b.Currency, Status: b.Status,
		AssignedTo: b.AssignedTo, OpenedAt: b.OpenedAt.Time, Evidence: b.Evidence,
	}
	if b.ResolvedAt.Valid {
		out.ResolvedAt = &b.ResolvedAt.Time
	}
	return out
}

func newID() string { return ulid.Make().String() }
