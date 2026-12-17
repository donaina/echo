package idempotency

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/oklog/ulid/v2"
)

// TTL is how long a key is remembered. It is longer than any client retry
// window the API documents.
const TTL = 24 * time.Hour

// abandonedAfter is when an in-progress key that created nothing is assumed
// to belong to a dead process. A live but slow one is still safe: its Bind
// finds the key gone and its transaction rolls back.
const abandonedAfter = time.Minute

// Record is a stored key and, once complete, the response it produced.
type Record struct {
	ID             string
	Fingerprint    string
	Status         string // "in_progress" or "completed"
	ResponseStatus int
	ResponseBody   []byte
	ResourceID     *string
	ExpiresAt      time.Time
}

// Store keeps keys in the calling service's own database. It is the source of
// truth; a cache in front of it would be a second answer, not a faster one.
type Store struct {
	pool *pgxpool.Pool
}

// NewStore returns a Store over pool, whose database has the idempotency_keys
// table.
func NewStore(pool *pgxpool.Pool) *Store {
	return &Store{pool: pool}
}

// Begin claims scope+key for this request. Inserted is true when this call
// created the claim and the caller should execute the request; false means an
// existing record is returned for a replay, a conflict or an in-progress
// refusal. An expired or abandoned record is removed and the claim is retried
// once.
func (s *Store) Begin(ctx context.Context, scope, key, fingerprint string, ttl time.Duration) (Record, bool, error) {
	expiresAt := time.Now().Add(ttl)
	for attempt := 0; attempt < 2; attempt++ {
		id := ulid.Make().String()
		var inserted string
		err := s.pool.QueryRow(ctx, `
			INSERT INTO idempotency_keys
				(id, idempotency_key, scope, request_fingerprint, status, created_at, expires_at)
			VALUES ($1, $2, $3, $4, 'in_progress', now(), $5)
			ON CONFLICT (scope, idempotency_key) DO NOTHING
			RETURNING id`,
			id, key, scope, fingerprint, expiresAt).Scan(&inserted)
		if err == nil {
			return Record{
				ID: inserted, Fingerprint: fingerprint, Status: "in_progress", ExpiresAt: expiresAt,
			}, true, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return Record{}, false, fmt.Errorf("idempotency: claim %q: %w", key, err)
		}

		rec, err := s.get(ctx, scope, key)
		if err != nil {
			return Record{}, false, err
		}
		if rec.ExpiresAt.After(time.Now()) {
			dropped, err := s.dropAbandoned(ctx, rec)
			if err != nil {
				return Record{}, false, err
			}
			if !dropped {
				return rec, false, nil
			}
			continue
		}
		if _, err := s.pool.Exec(ctx, `DELETE FROM idempotency_keys WHERE id = $1`, rec.ID); err != nil {
			return Record{}, false, fmt.Errorf("idempotency: drop expired %q: %w", key, err)
		}
	}
	return Record{}, false, fmt.Errorf("idempotency: could not claim key %q", key)
}

// Complete stores the response the request produced.
func (s *Store) Complete(ctx context.Context, id string, status int, body []byte, resourceID *string) error {
	_, err := s.pool.Exec(ctx, `
		UPDATE idempotency_keys
		SET status = 'completed',
		    response_status = $2,
		    response_body = NULLIF($3, ''),
		    resource_id = COALESCE($4, resource_id)
		WHERE id = $1`,
		id, status, string(body), resourceID)
	if err != nil {
		return fmt.Errorf("idempotency: complete: %w", err)
	}
	return nil
}

// Release deletes a key whose request created nothing, so a retry runs. The
// row lock settles the race with a commit still in flight: a transaction that
// called Bind holds the row, and this waits to see whether it committed.
func (s *Store) Release(ctx context.Context, id string) error {
	if _, err := s.pool.Exec(ctx, `
		DELETE FROM idempotency_keys
		WHERE id = $1 AND status = 'in_progress' AND resource_id IS NULL`, id); err != nil {
		return fmt.Errorf("idempotency: release: %w", err)
	}
	return nil
}

func (s *Store) dropAbandoned(ctx context.Context, rec Record) (bool, error) {
	if rec.Status != "in_progress" || rec.ResourceID != nil {
		return false, nil
	}
	tag, err := s.pool.Exec(ctx, `
		DELETE FROM idempotency_keys
		WHERE id = $1 AND status = 'in_progress' AND resource_id IS NULL
		  AND created_at < now() - $2::bigint * interval '1 second'`,
		rec.ID, int64(abandonedAfter.Seconds()))
	if err != nil {
		return false, fmt.Errorf("idempotency: drop abandoned: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

// Sweep deletes expired keys. It runs on a timer; the retention window is
// what makes "same key, same response" true for as long as a client may retry.
func (s *Store) Sweep(ctx context.Context) (int64, error) {
	tag, err := s.pool.Exec(ctx, `DELETE FROM idempotency_keys WHERE expires_at < now()`)
	if err != nil {
		return 0, fmt.Errorf("idempotency: sweep: %w", err)
	}
	return tag.RowsAffected(), nil
}

func (s *Store) get(ctx context.Context, scope, key string) (Record, error) {
	var (
		rec  Record
		body string
	)
	err := s.pool.QueryRow(ctx, `
		SELECT id, request_fingerprint, status,
		       coalesce(response_status, 0),
		       coalesce(response_body, ''),
		       resource_id, expires_at
		FROM idempotency_keys
		WHERE scope = $1 AND idempotency_key = $2`, scope, key).
		Scan(&rec.ID, &rec.Fingerprint, &rec.Status, &rec.ResponseStatus,
			&body, &rec.ResourceID, &rec.ExpiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Record{}, fmt.Errorf("idempotency: key %q vanished", key)
	}
	if err != nil {
		return Record{}, fmt.Errorf("idempotency: read %q: %w", key, err)
	}
	rec.ResponseBody = []byte(body)
	return rec, nil
}
