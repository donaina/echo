-- name: CreateDispute :one
INSERT INTO disputes (id, tenant_id, case_ref, user_id, transaction_ids, reason, opened_by)
VALUES ($1, $2, $3, $4, $5, $6, $7)
ON CONFLICT (tenant_id, case_ref) DO NOTHING
RETURNING *;

-- name: GetDispute :one
SELECT * FROM disputes WHERE id = $1;

-- name: GetDisputeByCase :one
SELECT * FROM disputes WHERE tenant_id = $1 AND case_ref = $2;

-- name: ListDisputes :many
SELECT * FROM disputes ORDER BY created_at DESC, id DESC LIMIT $1;

-- name: InsertAudit :exec
INSERT INTO audit_log (id, actor, action, subject, detail)
VALUES ($1, $2, $3, $4, sqlc.arg(detail)::jsonb);
