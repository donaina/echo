package wallet

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/donaina/echo/internal/ledger"
	apperr "github.com/donaina/echo/internal/platform/errors"
)

// Read from the ledger rather than counted as it happens, so that a restart
// loses none.
var suspenseCredits = promauto.NewGauge(prometheus.GaugeOpts{
	Name: "echo_suspense_credits_last_day",
	Help: "Credits to suspense in the last 24 hours: money that has no account.",
})

// ReportSuspense measures how many credits reached suspense in the last day.
func (s *Store) ReportSuspense(ctx context.Context) error {
	n, err := s.q.SuspenseCreditsSince(ctx, pgtype.Timestamptz{Time: time.Now().Add(-24 * time.Hour), Valid: true})
	if err != nil {
		return err
	}
	suspenseCredits.Set(float64(n)) // float: not money
	return nil
}

// railDestination is where money the switch delivered for accountID goes: that
// customer's wallet, frozen or not (ADR 0014), or suspense when there is no
// such wallet or it is closed.
func (s *Service) railDestination(ctx context.Context, accountID, currency string) (string, error) {
	if id, err := requireID("account_id", accountID); err == nil {
		acc, err := s.store.Account(ctx, id)
		if err == nil && acc.Type == ledger.AccountWallet && acc.Status != ledger.StatusClosed {
			return id, nil
		}
		// Not being able to look is not the same as there being no account.
		if err != nil && apperr.From(err).Code != apperr.AccountNotFound {
			return "", err
		}
	}
	suspense, err := s.store.SystemAccount(ctx, Tenant, ledger.AccountSuspense, currency)
	return suspense.ID, err
}
