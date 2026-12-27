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

-- name: DaysWithoutRun :many
-- Past business dates whose daily run is due and has not succeeded, newest
-- first, from the first day a run of this family covered: Echo has nothing to say
-- of the days before it. A run by hand of some older date does not move that
-- back. A run made before the cut-off saw only part of the day and does not count.
WITH clock AS (
    SELECT sqlc.arg(as_of)::timestamptz AT TIME ZONE 'UTC' AS now
), first AS (
    SELECT min(GREATEST(business_date, (started_at AT TIME ZONE 'UTC')::date - 1)) AS day
    FROM recon_runs WHERE split_part(kind, '-', 1) = split_part(sqlc.arg(kind)::text, '-', 1)
), days AS (
    SELECT d::date AS day, d + interval '1 day' + sqlc.arg(daily_hour)::int * interval '1 hour' AS due
    FROM clock JOIN first ON first.day IS NOT NULL, generate_series(
        GREATEST(first.day, clock.now::date - 31)::timestamp,
        (clock.now::date - 1)::timestamp, interval '1 day') AS d
)
SELECT days.day::date AS business_date,
       EXISTS (SELECT 1 FROM recon_runs r
               WHERE r.kind = sqlc.arg(kind) AND r.business_date = days.day AND r.currency = sqlc.arg(currency)
                 AND r.started_at > sqlc.arg(as_of)::timestamptz - interval '15 minutes') AS just_tried
FROM days, clock
WHERE days.due <= clock.now AND NOT EXISTS (
    SELECT 1 FROM recon_runs r
    WHERE r.kind = sqlc.arg(kind) AND r.business_date = days.day AND r.currency = sqlc.arg(currency)
      AND r.status = 'succeeded' AND r.started_at AT TIME ZONE 'UTC' >= days.due)
ORDER BY days.day DESC;

-- name: IntradayAge :one
-- Seconds since the last intraday run that succeeded or, if none has, since
-- the first was tried.
SELECT COALESCE(EXTRACT(EPOCH FROM now() - COALESCE(
           max(finished_at) FILTER (WHERE status = 'succeeded'), min(started_at))), 0)::float8 AS seconds
FROM recon_runs WHERE kind = 'core-intraday';

-- name: BreakAges :many
-- A kind whose breaks are all resolved is still listed, at zero.
SELECT kind, severity, count(*) FILTER (WHERE status <> 'resolved')::bigint AS open,
       COALESCE(EXTRACT(EPOCH FROM now() - min(opened_at) FILTER (WHERE status <> 'resolved')), 0)::float8 AS oldest_seconds
FROM breaks GROUP BY kind, severity;

-- name: OpenBreak :execrows
INSERT INTO breaks (id, run_id, kind, severity, account_ref, reference_number, amount_minor, currency)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
ON CONFLICT (kind, reference_number, currency) WHERE status <> 'resolved' DO NOTHING;

-- name: GetBreak :one
SELECT * FROM breaks WHERE id = $1;

-- name: LockBreak :one
SELECT status FROM breaks WHERE id = $1 FOR UPDATE;

-- name: ListBreaks :many
SELECT * FROM breaks
WHERE (sqlc.arg(status)::text = '' OR status = sqlc.arg(status))
  AND (sqlc.arg(severity)::text = '' OR severity = sqlc.arg(severity))
ORDER BY opened_at DESC, id DESC
LIMIT sqlc.arg(row_limit);

-- name: AssignBreak :one
UPDATE breaks SET status = 'assigned', assigned_to = $2 WHERE id = $1 RETURNING *;

-- name: ResolveBreak :one
UPDATE breaks
SET status = 'resolved', resolved_at = now(), evidence = sqlc.arg(evidence)::jsonb
WHERE id = $1 RETURNING *;

-- name: AddBreakEvent :exec
-- Stamped when it is written, not when its transaction began: one that waited
-- for the break's lock comes after the one it waited for.
INSERT INTO break_events (id, break_id, at, actor, from_status, to_status, note, evidence)
VALUES ($1, $2, clock_timestamp(), $3, $4, $5, $6, sqlc.arg(evidence)::jsonb);

-- name: BreakEvents :many
SELECT * FROM break_events WHERE break_id = $1 ORDER BY at;
