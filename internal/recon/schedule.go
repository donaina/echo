package recon

import (
	"context"
	"log/slog"
	"time"
)

// Scheduler runs the daily reconciliation after the core's cut-off and an
// intraday one for high-value movements. With the intraday run it also
// reconciles again any past rail day whose settlement changed. A run that fails
// is logged and retried on the next tick; a break that exists is not reopened.
type Scheduler struct {
	svc    *Service
	logger *slog.Logger

	Currency       string
	DailyHourUTC   int
	Rail           bool // run the rail settlement reconciliation too
	IntradayEvery  time.Duration
	HighValueMinor int64
	now            func() time.Time
}

// NewScheduler returns a Scheduler.
func NewScheduler(svc *Service, logger *slog.Logger) *Scheduler {
	return &Scheduler{
		svc: svc, logger: logger, Currency: "NGN", DailyHourUTC: 23,
		IntradayEvery: 15 * time.Minute, HighValueMinor: 1_000_000, now: time.Now,
	}
}

// Run schedules until ctx is canceled.
func (s *Scheduler) Run(ctx context.Context) {
	minute := time.NewTicker(time.Minute)
	defer minute.Stop()
	intraday := time.NewTicker(s.IntradayEvery)
	defer intraday.Stop()

	lastDaily := ""
	for {
		select {
		case <-ctx.Done():
			return
		case <-minute.C:
			now := s.now().UTC()
			today := now.Format("2006-01-02")
			if now.Hour() == s.DailyHourUTC && lastDaily != today {
				lastDaily = today
				yesterday := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC).
					AddDate(0, 0, -1)
				s.run(ctx, RunOptions{Kind: "core-daily", BusinessDate: yesterday, Currency: s.Currency})
				if s.Rail {
					s.runRail(ctx, yesterday)
				}
			}
		case <-intraday.C:
			now := s.now().UTC()
			today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
			s.run(ctx, RunOptions{
				Kind: "core-intraday", BusinessDate: today, Currency: s.Currency,
				MinAmount: s.HighValueMinor,
			})
			if s.Rail {
				s.recheckRail(ctx)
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

func (s *Scheduler) runRail(ctx context.Context, day time.Time) {
	run, err := s.svc.RunRail(ctx, RunOptions{Kind: "rail-daily", BusinessDate: day, Currency: s.Currency})
	if err != nil {
		s.logger.ErrorContext(ctx, "rail reconciliation failed", "err", err)
		return
	}
	s.logger.InfoContext(ctx, "rail reconciliation finished",
		"matched", run.Matched, "unexplained", run.Unexplained)
}

func (s *Scheduler) run(ctx context.Context, opts RunOptions) {
	run, err := s.svc.Run(ctx, opts)
	if err != nil {
		s.logger.ErrorContext(ctx, "reconciliation failed", "kind", opts.Kind, "err", err)
		return
	}
	s.logger.InfoContext(ctx, "reconciliation finished",
		"kind", run.Kind, "matched", run.Matched, "unexplained", run.Unexplained)
}
