package wallet

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/oklog/ulid/v2"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/donaina/echo/internal/ledger"
	"github.com/donaina/echo/internal/wallet/walletdb"
)

var (
	derivationDuration = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "echo_balance_derivation_duration_seconds",
		Help:    "Balance derivation time, by whether a checkpoint was used.",
		Buckets: []float64{.001, .002, .005, .01, .02, .05, .1, .25, .5}, // float: not money
	}, []string{"kind"})

	checkpointsCreated = promauto.NewCounter(prometheus.CounterOpts{
		Name: "echo_balance_checkpoints_created_total",
		Help: "Checkpoints written.",
	})

	checkpointsDeleted = promauto.NewCounter(prometheus.CounterOpts{
		Name: "echo_balance_checkpoints_deleted_total",
		Help: "Checkpoints found wrong and removed. Zero, always, or derivation is lying.",
	})

	integrityBreaks = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "echo_ledger_integrity_breaks_open",
		Help: "Accounts whose checkpoint disagrees with the entries.",
	})
)

// Checkpoint is a boundary and the exact balance through it.
type Checkpoint struct {
	ID            string
	AccountID     string
	AsOfCreatedAt time.Time
	AsOfEntryID   string
	BalanceMinor  ledger.AmountMinor
	EntryCount    int64
	CreatedAt     time.Time
}

// Balance derives an account's balance from its latest checkpoint plus the
// entries strictly after it. With no checkpoint it is the full sum — correct,
// and slower (ADR 0008).
func (s *Store) Balance(ctx context.Context, accountID string) (ledger.AmountMinor, error) {
	start := time.Now()
	defer func() { derivationDuration.WithLabelValues("checkpoint").Observe(time.Since(start).Seconds()) }()
	return balanceFrom(ctx, s.q, accountID)
}

// balanceFrom is the derivation every reader shares: the ledger balance in a
// query, and the available-balance check inside a lock.
func balanceFrom(ctx context.Context, q *walletdb.Queries, accountID string) (ledger.AmountMinor, error) {
	cp, err := q.GetLatestCheckpoint(ctx, accountID)
	if errors.Is(err, pgx.ErrNoRows) {
		start := time.Now()
		n, err := q.GetAccountBalance(ctx, accountID)
		derivationDuration.WithLabelValues("full").Observe(time.Since(start).Seconds())
		if err != nil {
			return 0, mapError(err)
		}
		return ledger.AmountMinor(n), nil
	}
	if err != nil {
		return 0, mapError(err)
	}
	after, err := q.SumEntriesAfter(ctx, walletdb.SumEntriesAfterParams{
		AccountID:     accountID,
		AsOfCreatedAt: cp.AsOfCreatedAt,
		AsOfEntryID:   cp.AsOfEntryID,
	})
	if err != nil {
		return 0, mapError(err)
	}
	return ledger.AmountMinor(cp.BalanceMinor + after), nil
}

// CreateCheckpoint writes a checkpoint at the account's current tip. It takes
// the account lock, so the boundary and the total describe a state that
// existed: no entry can slip between the sum and the boundary line.
func (s *Store) CreateCheckpoint(ctx context.Context, accountID string) (Checkpoint, error) {
	var out Checkpoint
	err := s.withAccountLocks(ctx, []string{accountID}, func(ctx context.Context, q *walletdb.Queries, _ map[string]ledger.Account) error {
		tip, err := q.LatestEntry(ctx, accountID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil // nothing posted yet: there is no boundary to record
		}
		if err != nil {
			return err
		}
		balance, err := q.GetAccountBalance(ctx, accountID)
		if err != nil {
			return err
		}
		count, err := q.CountEntries(ctx, accountID)
		if err != nil {
			return err
		}
		row, err := q.InsertCheckpoint(ctx, walletdb.InsertCheckpointParams{
			ID:            ulid.Make().String(),
			AccountID:     accountID,
			AsOfCreatedAt: tip.CreatedAt,
			AsOfEntryID:   tip.ID,
			BalanceMinor:  balance,
			EntryCount:    count,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil // this exact boundary already has a checkpoint
		}
		if err != nil {
			return err
		}
		checkpointsCreated.Inc()
		out = checkpointFromRow(row)
		return nil
	})
	if err != nil {
		return Checkpoint{}, err
	}
	return out, nil
}

// VerifyCheckpoint recomputes an account from scratch and compares with what
// the checkpoint claims. A disagreement deletes the checkpoint — a wrong cache
// is removed, never repaired — and reports the divergence.
func (s *Store) VerifyCheckpoint(ctx context.Context, accountID string) (bool, error) {
	full, err := s.q.GetAccountBalance(ctx, accountID)
	if err != nil {
		return false, mapError(err)
	}
	derived, err := balanceFrom(ctx, s.q, accountID)
	if err != nil {
		return false, err
	}
	if ledger.AmountMinor(full) == derived {
		return true, nil
	}
	if err := s.q.DeleteCheckpoints(ctx, accountID); err != nil {
		return false, fmt.Errorf("wallet: delete checkpoint %s: %w", accountID, err)
	}
	checkpointsDeleted.Inc()
	integrityBreaks.Inc()
	return false, fmt.Errorf("wallet: account %s derives %d but the entries sum to %d", accountID, derived, full)
}

// IntegritySweep verifies up to limit accounts, oldest checkpoint first, so a
// daily run covers every account over time and a sample every hour.
func (s *Store) IntegritySweep(ctx context.Context, limit int32) (checked, breaks int, err error) {
	rows, err := s.pool.Query(ctx, `
		SELECT a.id FROM accounts a
		LEFT JOIN LATERAL (
			SELECT created_at FROM balance_checkpoints c
			WHERE c.account_id = a.id
			ORDER BY c.as_of_created_at DESC LIMIT 1
		) latest ON true
		ORDER BY latest.created_at NULLS FIRST
		LIMIT $1`, limit)
	if err != nil {
		return 0, 0, fmt.Errorf("wallet: integrity sweep: %w", err)
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, 0, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, 0, err
	}

	for _, id := range ids {
		checked++
		ok, err := s.VerifyCheckpoint(ctx, id)
		if err != nil {
			breaks++
			continue
		}
		_ = ok
	}
	integrityBreaks.Set(float64(breaks)) // float: not money
	return checked, breaks, nil
}

func checkpointFromRow(c walletdb.BalanceCheckpoint) Checkpoint {
	return Checkpoint{
		ID: c.ID, AccountID: c.AccountID, AsOfCreatedAt: c.AsOfCreatedAt.Time,
		AsOfEntryID: c.AsOfEntryID, BalanceMinor: ledger.AmountMinor(c.BalanceMinor),
		EntryCount: c.EntryCount, CreatedAt: c.CreatedAt.Time,
	}
}

// CheckpointDue accounts, oldest-checkpointed first, so a periodic run covers
// every account without rescanning the ledger each time.
func (s *Store) CheckpointDue(ctx context.Context, minAge time.Duration, limit int32) (int, error) {
	ids, err := s.q.AccountsNeedingCheckpoint(ctx, walletdb.AccountsNeedingCheckpointParams{
		MinAgeSeconds: int64(minAge.Seconds()),
		RowLimit:      limit,
	})
	if err != nil {
		return 0, fmt.Errorf("wallet: accounts needing a checkpoint: %w", err)
	}
	created := 0
	for _, id := range ids {
		cp, err := s.CreateCheckpoint(ctx, id)
		if err != nil {
			return created, err
		}
		if cp.ID != "" {
			created++
		}
	}
	return created, nil
}
