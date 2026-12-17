-- name: BindIdempotencyKey :execrows
UPDATE idempotency_keys SET resource_id = sqlc.arg(resource_id)::text
WHERE id = sqlc.arg(id) AND status = 'in_progress' AND resource_id IS NULL;
