-- name: CreatePosting :one
INSERT INTO postings (
    id, transaction_id, tenant_id, operation_type, account_id, core_account_ref,
    amount_minor, currency, value_date, reference_number, status, next_attempt_at, last_error,
    reverses_reference
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11,
          now() + sqlc.arg(delay_seconds)::bigint * interval '1 second', $12, sqlc.arg(reverses_reference))
RETURNING *;

-- name: GetAccountMapping :one
SELECT * FROM account_mappings
WHERE payments_account_id = $1 AND status = 'active';

-- name: UpsertAccountMapping :one
INSERT INTO account_mappings (payments_account_id, core_account_ref, core_product)
VALUES ($1, $2, $3)
ON CONFLICT (payments_account_id) DO UPDATE
SET core_account_ref = EXCLUDED.core_account_ref,
    core_product = EXCLUDED.core_product,
    status = 'active'
RETURNING *;

-- name: OldestOpenPostings :many
SELECT status, EXTRACT(EPOCH FROM now() - min(created_at))::bigint AS oldest_seconds
FROM postings WHERE status IN ('pending', 'unknown', 'blocked') GROUP BY status;

-- name: DuePostings :many
-- Blocked postings wait for someone to map their account, so they take only
-- the room the others leave: enough of them would otherwise stop every posting.
-- A claim keeps other wallets away until its lease ends.
WITH due AS (
    SELECT id FROM postings
    WHERE status IN ('pending', 'unknown', 'blocked') AND next_attempt_at <= now()
    ORDER BY status = 'blocked', next_attempt_at
    LIMIT sqlc.arg(batch)
    FOR UPDATE SKIP LOCKED
)
UPDATE postings p
SET attempts = p.attempts + 1, updated_at = now(),
    next_attempt_at = now() + sqlc.arg(lease_seconds)::bigint * interval '1 second'
FROM due
WHERE p.id = due.id
RETURNING p.*;

-- name: MarkPosted :exec
UPDATE postings
SET status = 'posted', core_ref = $2, last_error = NULL, updated_at = now()
WHERE id = $1;

-- name: MarkRejected :execrows
-- An answer from the core is final: here and below, a worker that lost its
-- claim cannot replace one. Only SettleRefusedPosting can.
UPDATE postings
SET status = sqlc.arg(new_status), core_ref = sqlc.arg(core_ref), last_error = sqlc.arg(last_error),
    updated_at = now()
WHERE id = sqlc.arg(id)
  AND status IN ('pending', 'unknown', 'blocked');

-- name: MarkUnknown :exec
UPDATE postings
SET status = 'unknown', last_error = $2, updated_at = now(),
    next_attempt_at = now() + $3::bigint * interval '1 second'
WHERE id = $1
  AND status IN ('pending', 'unknown', 'blocked');

-- name: RetryPosting :exec
UPDATE postings
SET last_error = $2, updated_at = now(),
    next_attempt_at = now() + $3::bigint * interval '1 second'
WHERE id = $1;

-- name: MarkBlocked :exec
UPDATE postings
SET status = 'blocked', last_error = $2, updated_at = now(),
    next_attempt_at = now() + $3::bigint * interval '1 second'
WHERE id = $1
  AND status IN ('pending', 'unknown', 'blocked');

-- name: MarkResolved :exec
UPDATE postings
SET status = sqlc.arg(new_status), core_ref = NULLIF(sqlc.arg(core_ref)::text, ''),
    last_error = NULL, updated_at = now()
WHERE id = sqlc.arg(id)
  AND status IN ('pending', 'unknown', 'blocked');

-- name: FreezeAccount :exec
UPDATE accounts SET status = 'frozen', updated_at = now(), version = version + 1
WHERE id = $1 AND status = 'active';

-- name: PostingsBetween :many
SELECT * FROM postings
WHERE value_date BETWEEN sqlc.arg(from_date) AND sqlc.arg(to_date) AND currency = sqlc.arg(currency)
ORDER BY created_at, id;

-- name: PostingByTransaction :one
SELECT * FROM postings WHERE transaction_id = $1;

-- name: PostingByReference :one
SELECT * FROM postings WHERE reference_number = $1;

-- name: RailNetBetween :one
SELECT COALESCE(SUM(e.delta_minor), 0)::bigint AS total, count(*)::bigint AS entries
FROM entries e
JOIN accounts a ON a.id = e.account_id
JOIN transactions t ON t.id = e.transaction_id
WHERE a.account_type = 'rail' AND a.currency = sqlc.arg(currency)
  AND t.value_date >= sqlc.arg(from_date) AND t.value_date < sqlc.arg(to_date)
  -- A value date is at most a day later than its entries, so with from_time a
  -- day early this drops no row; it lets the entries index skip the days before.
  AND e.created_at >= sqlc.arg(from_time);
