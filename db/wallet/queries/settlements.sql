-- name: SettleRefusedPosting :execrows
-- The one way out of a refusal, and only by command (ADR 0013).
UPDATE postings
SET status = sqlc.arg(new_status), core_ref = COALESCE(NULLIF(sqlc.arg(core_ref)::text, ''), core_ref),
    updated_at = now()
WHERE id = sqlc.arg(id) AND status IN ('rejected', 'resolved-rejected');

-- name: ReopenAccount :execrows
-- The caller holds the account's lock, so a refusal still being recorded
-- freezes the account again after this.
UPDATE accounts a SET status = 'active', updated_at = now(), version = version + 1
WHERE a.id = $1 AND a.status = 'frozen'
  AND NOT EXISTS (
    SELECT 1 FROM postings p
    WHERE p.account_id = a.id AND p.status IN ('rejected', 'resolved-rejected'));

-- name: TouchesRail :one
SELECT EXISTS (
    SELECT 1 FROM entries e JOIN accounts a ON a.id = e.account_id
    WHERE e.transaction_id = $1 AND a.account_type = 'rail');

-- name: CreatePostingSettlement :one
INSERT INTO posting_settlements (id, posting_id, outcome, reason, evidence, status, proposed_by, closed_at)
VALUES ($1, $2, $3, $4, $5, sqlc.arg(status)::text, $6,
        CASE WHEN sqlc.arg(status)::text = 'open' THEN NULL ELSE now() END)
RETURNING *;

-- name: ClosePostingSettlement :one
UPDATE posting_settlements
SET status = sqlc.arg(status), approved_by = sqlc.arg(approved_by),
    transaction_id = sqlc.arg(transaction_id), closed_at = now()
WHERE id = sqlc.arg(id) AND status = 'open'
RETURNING *;

-- name: ReplacePostingSettlements :exec
UPDATE posting_settlements SET status = sqlc.arg(status), closed_at = now()
WHERE posting_id = sqlc.arg(posting_id) AND status = 'open';

-- name: GetPostingSettlement :one
SELECT * FROM posting_settlements WHERE id = $1;

-- name: GetPosting :one
SELECT * FROM postings WHERE id = $1;
