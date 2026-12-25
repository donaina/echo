-- name: CreateRun :one
INSERT INTO recon_runs (id, kind, business_date, currency, status)
VALUES ($1, $2, $3, $4, 'running')
RETURNING *;

-- name: FinishRun :exec
UPDATE recon_runs
SET status = $2, finished_at = now(), matched = $3, unmatched_payments = $4,
    unmatched_core = $5, unexplained = $6, summary = sqlc.arg(summary)::jsonb
WHERE id = $1;

-- name: GetRun :one
SELECT * FROM recon_runs WHERE id = $1;

-- name: LastRailCycle :one
SELECT COALESCE(summary->>'cycle_closed_at', '')::text AS cycle_closed_at FROM recon_runs
WHERE kind = 'rail-daily' AND status = 'succeeded'
  AND business_date = sqlc.arg(business_date) AND currency = sqlc.arg(currency)
ORDER BY started_at DESC, id DESC LIMIT 1;

-- name: ListRuns :many
SELECT * FROM recon_runs ORDER BY started_at DESC, id DESC LIMIT $1;

-- name: OpenBreak :execrows
INSERT INTO breaks (id, run_id, kind, severity, account_ref, reference_number, amount_minor, currency)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
ON CONFLICT (kind, reference_number, currency) WHERE status <> 'resolved' DO NOTHING;

-- name: GetBreak :one
SELECT * FROM breaks WHERE id = $1;

-- name: ListBreaks :many
SELECT * FROM breaks
WHERE (sqlc.arg(status)::text = '' OR status = sqlc.arg(status))
  AND (sqlc.arg(severity)::text = '' OR severity = sqlc.arg(severity))
ORDER BY opened_at DESC, id DESC
LIMIT sqlc.arg(row_limit);

-- name: AssignBreak :execrows
UPDATE breaks SET status = 'assigned', assigned_to = $2 WHERE id = $1 AND status = 'open';

-- name: ResolveBreak :execrows
UPDATE breaks
SET status = 'resolved', resolved_at = now(), evidence = sqlc.arg(evidence)::jsonb
WHERE id = $1 AND status <> 'resolved';

-- name: AddBreakEvent :exec
INSERT INTO break_events (id, break_id, actor, from_status, to_status, note, evidence)
VALUES ($1, $2, $3, $4, $5, $6, sqlc.arg(evidence)::jsonb);

-- name: BreakEvents :many
SELECT * FROM break_events WHERE break_id = $1 ORDER BY at;
