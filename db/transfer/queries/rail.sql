-- name: EnsureRailSession :one
INSERT INTO rail_sessions (id, business_date, opened_at, cutoff_at)
VALUES ($1, $2, $3, $4)
ON CONFLICT (id) DO UPDATE SET id = EXCLUDED.id
RETURNING *;

-- name: CloseRailSession :exec
UPDATE rail_sessions SET state = 'closed', closed_at = now() WHERE id = $1 AND state = 'open';

-- name: GetRailSession :one
SELECT * FROM rail_sessions WHERE id = $1;

-- name: CreateRailInstruction :execrows
INSERT INTO rail_instructions (
    id, session_id, direction, instruction_id, reference_number, account_id,
    destination_account, amount_minor, currency, status
) VALUES (sqlc.arg(id), sqlc.arg(session_id), sqlc.arg(direction), sqlc.arg(instruction_id),
          sqlc.arg(reference_number), sqlc.arg(account_id), sqlc.arg(destination_account),
          sqlc.arg(amount_minor), sqlc.arg(currency), sqlc.arg(status))
ON CONFLICT (session_id, direction, instruction_id) DO NOTHING;

-- name: GetRailInstruction :one
SELECT * FROM rail_instructions
WHERE session_id = $1 AND direction = $2 AND instruction_id = $3;

-- name: GetOutboundInstruction :one
SELECT * FROM rail_instructions
WHERE direction = 'outbound' AND instruction_id = $1
ORDER BY created_at
LIMIT 1;

-- name: SaveNameEnquiry :exec
INSERT INTO name_enquiries (transfer_id, enquiry_ref)
VALUES ($1, $2)
ON CONFLICT (transfer_id) DO NOTHING;

-- name: GetNameEnquiry :one
SELECT enquiry_ref FROM name_enquiries WHERE transfer_id = $1;

-- name: UpdateRailInstruction :exec
-- An answer is never replaced by not knowing: a status query that was in
-- flight when operators settled the instruction may still come back unknown.
UPDATE rail_instructions
SET status = sqlc.arg(new_status), rail_ref = sqlc.arg(rail_ref), code = sqlc.arg(code),
    detail = sqlc.arg(detail), updated_at = now()
WHERE id = sqlc.arg(id)
  AND NOT (sqlc.arg(new_status) = 'unknown' AND status <> 'unknown');

-- name: RailInstructionsForSession :many
SELECT * FROM rail_instructions WHERE session_id = $1 ORDER BY created_at, id;

-- name: RailInstructionsForDay :many
SELECT i.* FROM rail_instructions i
JOIN rail_sessions s ON s.id = i.session_id
WHERE s.business_date = sqlc.arg(business_date) AND i.currency = sqlc.arg(currency)
ORDER BY i.created_at, i.id;

-- name: UpsertSettlementCycle :one
INSERT INTO settlement_cycles (id, business_date, currency, inbound_minor, outbound_minor, net_position_minor)
VALUES ($1, $2, $3, $4, $5, $6)
ON CONFLICT (business_date, currency) DO UPDATE
SET inbound_minor = EXCLUDED.inbound_minor,
    outbound_minor = EXCLUDED.outbound_minor,
    net_position_minor = EXCLUDED.net_position_minor,
    closed_at = now()
RETURNING *;

-- name: ListSettlementCycles :many
SELECT * FROM settlement_cycles ORDER BY business_date DESC, currency LIMIT $1;

-- name: GetSettlementCycle :one
SELECT * FROM settlement_cycles WHERE business_date = $1 AND currency = $2;
