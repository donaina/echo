-- name: ClaimInbox :execrows
INSERT INTO inbox (consumer_name, event_id) VALUES ($1, $2)
ON CONFLICT DO NOTHING;

-- name: CreateNotification :one
INSERT INTO notifications (id, tenant_id, user_id, channel, template, payload)
VALUES ($1, $2, $3, $4, $5, sqlc.arg(payload)::jsonb)
RETURNING *;

-- name: DueNotifications :many
WITH due AS (
    SELECT id FROM notifications
    WHERE status = 'pending' AND next_attempt_at <= now()
    ORDER BY next_attempt_at
    LIMIT $1
    FOR UPDATE SKIP LOCKED
)
UPDATE notifications n
SET attempts = n.attempts + 1, updated_at = now()
FROM due
WHERE n.id = due.id
RETURNING n.*;

-- name: MarkSent :exec
UPDATE notifications
SET status = 'sent', provider_ref = $2, last_error = NULL, updated_at = now()
WHERE id = $1;

-- name: MarkRetry :exec
UPDATE notifications
SET last_error = $2, next_attempt_at = now() + $3::bigint * interval '1 millisecond',
    updated_at = now()
WHERE id = $1 AND status = 'pending';

-- name: MarkDead :exec
UPDATE notifications
SET status = 'dead', last_error = $2, updated_at = now()
WHERE id = $1;

-- name: OptedOut :one
SELECT COALESCE((SELECT opted_out FROM preferences WHERE user_id = $1 AND channel = $2), false)::boolean AS opted_out;

-- name: ListNotifications :many
SELECT * FROM notifications
WHERE user_id = $1
ORDER BY created_at DESC, id DESC
LIMIT $2;
