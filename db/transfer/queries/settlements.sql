-- name: SupersedeProposals :exec
UPDATE settlement_proposals SET status = 'superseded', closed_at = now()
WHERE transfer_id = $1 AND status = 'open';

-- name: CreateProposal :one
INSERT INTO settlement_proposals (id, transfer_id, session_id, outcome, reason, evidence, proposed_by)
VALUES ($1, $2, $3, $4, $5, $6, $7)
RETURNING *;

-- name: GetProposal :one
SELECT * FROM settlement_proposals WHERE id = $1;

-- name: CloseProposal :one
UPDATE settlement_proposals
SET status = sqlc.arg(status), approved_by = sqlc.arg(approved_by), closed_at = now()
WHERE id = sqlc.arg(id) AND status = 'open'
RETURNING *;

-- name: LockSaga :one
SELECT * FROM transfer_sagas WHERE id = $1 FOR UPDATE;

-- name: SettleUnknownInstruction :execrows
-- The operators' answer. It never replaces one the switch gave.
UPDATE rail_instructions
SET status = sqlc.arg(new_status), detail = sqlc.arg(detail), updated_at = now()
WHERE direction = 'outbound' AND instruction_id = sqlc.arg(instruction_id) AND status = 'unknown';
