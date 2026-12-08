-- name: ClaimInbox :execrows
INSERT INTO inbox (consumer_name, event_id) VALUES ($1, $2)
ON CONFLICT DO NOTHING;

-- name: InsertProjectedEvent :execrows
INSERT INTO proj_events (
    event_id, type, occurred_at, tenant_id, correlation_id, causation_id,
    partition_key, schema_ref, payload
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, sqlc.arg(payload)::jsonb)
ON CONFLICT (event_id) DO NOTHING;

-- name: EventsAfter :many
SELECT * FROM proj_events
WHERE cursor > sqlc.arg(after_cursor)
  AND (sqlc.arg(type_filter)::text = '' OR type = ANY (string_to_array(sqlc.arg(type_filter), ',')))
ORDER BY cursor
LIMIT sqlc.arg(row_limit);

-- name: Watermark :one
SELECT COALESCE(max(ingested_at), now())::timestamptz AS as_of FROM proj_events;

-- name: EventsForAccount :many
SELECT * FROM proj_events
WHERE payload->'data'->>'account_id' = sqlc.arg(account_id)::text
   OR payload->'data'->>'from_account' = sqlc.arg(account_id)::text
   OR payload->'data'->>'to_account' = sqlc.arg(account_id)::text
   OR partition_key = sqlc.arg(account_id)::text
ORDER BY cursor DESC
LIMIT sqlc.arg(row_limit);
