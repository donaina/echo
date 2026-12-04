-- name: CreateSubscription :one
INSERT INTO subscriptions (id, tenant_id, owner_ref, url, event_types, secret_ciphertext)
VALUES ($1, $2, $3, $4, $5, $6)
RETURNING *;

-- name: GetSubscription :one
SELECT * FROM subscriptions WHERE id = $1;

-- name: ListSubscriptions :many
SELECT * FROM subscriptions WHERE owner_ref = $1 ORDER BY created_at DESC;

-- name: SubscribedTo :many
SELECT * FROM subscriptions
WHERE status = 'active' AND sqlc.arg(event_type)::text = ANY (event_types)
ORDER BY created_at;

-- name: SetSubscriptionStatus :exec
UPDATE subscriptions SET status = $2, updated_at = now() WHERE id = $1;

-- name: CreateDelivery :execrows
INSERT INTO deliveries (id, subscription_id, event_id, event_type, payload)
VALUES ($1, $2, $3, $4, sqlc.arg(payload)::jsonb)
ON CONFLICT (subscription_id, event_id) DO NOTHING;

-- name: ClaimInbox :execrows
INSERT INTO inbox (consumer_name, event_id) VALUES ($1, $2)
ON CONFLICT DO NOTHING;

-- name: DueDeliveries :many
WITH due AS (
    SELECT id FROM deliveries
    WHERE status = 'pending' AND next_attempt_at <= now()
    ORDER BY next_attempt_at
    LIMIT $1
    FOR UPDATE SKIP LOCKED
)
UPDATE deliveries d
SET attempts = d.attempts + 1
FROM due
WHERE d.id = due.id
RETURNING d.*;

-- name: MarkDelivered :exec
UPDATE deliveries
SET status = 'delivered', delivered_at = now(), last_status = $2, last_error = NULL
WHERE id = $1;

-- name: MarkDeliveryRetry :exec
UPDATE deliveries
SET last_status = $2, last_error = $3,
    next_attempt_at = now() + $4::bigint * interval '1 millisecond'
WHERE id = $1 AND status = 'pending';

-- name: MarkDeliveryDead :exec
UPDATE deliveries
SET status = 'dead', last_status = $2, last_error = $3
WHERE id = $1;

-- name: CountDeadDeliveries :one
SELECT count(*)::bigint AS dead
FROM deliveries
WHERE subscription_id = $1 AND status = 'dead' AND created_at > now() - interval '24 hours';

-- name: RequeueDeliveries :execrows
UPDATE deliveries
SET status = 'pending', attempts = 0, next_attempt_at = now(), last_error = NULL
WHERE subscription_id = $1
  AND created_at BETWEEN sqlc.arg(from_time) AND sqlc.arg(to_time)
  AND status IN ('delivered', 'dead');

-- name: InsertAudit :exec
INSERT INTO audit_log (id, actor, action, subject, detail)
VALUES ($1, $2, $3, $4, sqlc.arg(detail)::jsonb);
