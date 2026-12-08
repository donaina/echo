-- name: CreateReviewHold :one
INSERT INTO holds (id, tenant_id, account_id, amount_minor, currency, reference,
                   created_by, kind, expires_at)
VALUES (sqlc.arg(id), sqlc.arg(tenant_id), sqlc.arg(account_id), sqlc.arg(amount_minor),
        sqlc.arg(currency), sqlc.arg(reference), sqlc.arg(created_by), 'review',
        now() + interval '100 years')
RETURNING *;

-- name: CreateStatement :one
INSERT INTO statements (id, account_id, from_date, to_date)
VALUES ($1, $2, $3, $4)
RETURNING *;

-- name: FinishStatement :exec
UPDATE statements SET status = $2, path = $3, totals = sqlc.arg(totals)::jsonb WHERE id = $1;

-- name: GetStatement :one
SELECT * FROM statements WHERE id = $1;

-- name: StatementTotals :one
SELECT COALESCE(SUM(delta_minor), 0)::bigint AS total, count(*)::bigint AS entries
FROM entries
WHERE account_id = sqlc.arg(account_id)
  AND created_at >= sqlc.arg(from_time) AND created_at < sqlc.arg(to_time);

-- name: InsertAudit :exec
INSERT INTO audit_log (id, actor, action, subject, detail)
VALUES ($1, $2, $3, $4, sqlc.arg(detail)::jsonb);

-- name: ListEntriesRange :many
SELECT * FROM entries
WHERE account_id = sqlc.arg(account_id)
  AND created_at >= sqlc.arg(from_time) AND created_at < sqlc.arg(to_time)
ORDER BY created_at, id;
