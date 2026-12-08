-- name: CreateAccount :one
INSERT INTO accounts (id, tenant_id, owner_ref, account_type, currency, status)
VALUES ($1, $2, $3, $4, $5, $6)
RETURNING *;

-- name: GetAccount :one
SELECT * FROM accounts WHERE id = $1;

-- name: LockAccount :one
SELECT * FROM accounts WHERE id = $1 FOR UPDATE;

-- name: GetSystemAccount :one
SELECT * FROM accounts
WHERE tenant_id = $1 AND account_type = $2 AND currency = $3;

-- name: GetAccountBalance :one
SELECT COALESCE(SUM(delta_minor), 0)::bigint AS balance
FROM entries
WHERE account_id = $1;

-- name: GetLatestCheckpoint :one
SELECT * FROM balance_checkpoints
WHERE account_id = $1
ORDER BY as_of_created_at DESC, as_of_entry_id DESC
LIMIT 1;

-- name: SumEntriesAfter :one
SELECT COALESCE(SUM(delta_minor), 0)::bigint AS total
FROM entries
WHERE account_id = sqlc.arg(account_id)
  AND (created_at > sqlc.arg(as_of_created_at)
       OR (created_at = sqlc.arg(as_of_created_at) AND id > sqlc.arg(as_of_entry_id)));

-- name: LatestEntry :one
SELECT id, created_at FROM entries
WHERE account_id = $1
ORDER BY created_at DESC, id DESC
LIMIT 1;

-- name: InsertCheckpoint :one
INSERT INTO balance_checkpoints (
    id, account_id, as_of_created_at, as_of_entry_id, balance_minor, entry_count, verified_at
) VALUES ($1, $2, $3, $4, $5, $6, now())
ON CONFLICT (account_id, as_of_created_at, as_of_entry_id) DO NOTHING
RETURNING *;

-- name: DeleteCheckpoints :exec
DELETE FROM balance_checkpoints WHERE account_id = $1;

-- name: CountEntries :one
SELECT count(*)::bigint FROM entries WHERE account_id = $1;

-- name: AccountsNeedingCheckpoint :many
SELECT a.id
FROM accounts a
LEFT JOIN LATERAL (
    SELECT as_of_created_at FROM balance_checkpoints c
    WHERE c.account_id = a.id
    ORDER BY c.as_of_created_at DESC LIMIT 1
) latest ON true
WHERE latest.as_of_created_at IS NULL
   OR latest.as_of_created_at < now() - sqlc.arg(min_age_seconds)::bigint * interval '1 second'
ORDER BY a.created_at
LIMIT sqlc.arg(row_limit);
