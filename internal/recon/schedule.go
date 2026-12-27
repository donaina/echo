package recon

import (
	"context"
	"log/slog"
	"time"
)

// Scheduler runs the daily reconciliation after the core's cut-off and an
// intraday one for high-value movements. With the intraday run it also
// reconciles again any past rail day whose settlement changed. Whether a day is
// done is read from the database: one that failed, or that passed while the
// service was down, is tried until it succeeds. A break that exists is not
// reopened.
type Scheduler struct {
	svc    *Service
	logger *slog.Logger

	Currency       string
	DailyHourUTC   int
	Rail           bool // run the rail settlement reconciliation too
	IntradayEvery  time.Duration
	HighValueMinor int64
}

// NewScheduler returns a Scheduler.
func NewScheduler(svc *Service, logger *slog.Logger) *Scheduler {
	return &Scheduler{
		svc: svc, logger: logger, Currency: "NGN", DailyHourUTC: 23,
		IntradayEvery: 15 * time.Minute, HighValueMinor: 1_000_000,
	}
}

// Run schedules until ctx is canceled.
func (s *Scheduler) Run(ctx context.Context) {
	minute := time.NewTicker(time.Minute)
	defer minute.Stop()
	intraday := time.NewTicker(s.IntradayEvery)
	defer intraday.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-minute.C:
			s.RunMissingDays(ctx, time.Now())
			if err := s.Report(ctx, time.Now()); err != nil && ctx.Err() == nil {
				s.logger.WarnContext(ctx, "report reconciliation", "err", err)
			}
		case <-intraday.C:
			s.run(ctx, RunOptions{
				Kind: "core-intraday", BusinessDate: time.Now().UTC().Truncate(24 * time.Hour),
				Currency: s.Currency, MinAmount: s.HighValueMinor,
			})
			if s.Rail {
				s.recheckRail(ctx)
			}
		}
	}
}

func (s *Scheduler) dailyKinds() []string {
	if s.Rail {
		return []string{"core-daily", "rail-daily"}
	}
	return []string{"core-daily"}
}

// RunMissingDays runs every daily reconciliation that is due at now and has not
// succeeded. One tried in the last fifteen minutes is left for later.
func (s *Scheduler) RunMissingDays(ctx context.Context, now time.Time) {
	for _, kind := range s.dailyKinds() {
		days, err := s.svc.store.daysWithoutRun(ctx, kind, s.Currency, s.DailyHourUTC, now)
		if err != nil {
			s.logger.ErrorContext(ctx, "find days to reconcile", "kind", kind, "err", err)
			continue
		}
		for _, d := range days {
			if !d.JustTried && ctx.Err() == nil {
				s.run(ctx, RunOptions{Kind: kind, BusinessDate: d.BusinessDate.Time, Currency: s.Currency})
			}
		}
	}
}

// recheckRail reconciles days whose cycle changed after they were reconciled.
func (s *Scheduler) recheckRail(ctx context.Context) {
	ran, err := s.svc.RecheckRail(ctx, s.Currency)
	if err != nil {
		s.logger.ErrorContext(ctx, "rail recheck failed", "err", err)
	}
	if ran > 0 {
		s.logger.InfoContext(ctx, "rail recheck finished", "days", ran)
	}
}

func (s *Scheduler) run(ctx context.Context, opts RunOptions) {
	reconcile := s.svc.Run
	if opts.Kind == "rail-daily" {
		reconcile = s.svc.RunRail
	}
	day := opts.BusinessDate.Format(time.DateOnly)
	run, err := reconcile(ctx, opts)
	if err != nil {
		s.logger.ErrorContext(ctx, "reconciliation failed", "kind", opts.Kind, "business_date", day, "err", err)
		return
	}
	s.logger.InfoContext(ctx, "reconciliation finished", "kind", run.Kind, "business_date", day,
		"matched", run.Matched, "unexplained", run.Unexplained)
}
