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

-- name: CloseSettlementCycle :one
INSERT INTO settlement_cycles (id, business_date, currency, inbound_minor, outbound_minor, net_position_minor, checked_at)
SELECT sqlc.arg(id), sqlc.arg(business_date)::date, sqlc.arg(currency),
       COALESCE(SUM(t.inbound_minor), 0)::bigint, COALESCE(SUM(t.outbound_minor), 0)::bigint,
       COALESCE(SUM(t.inbound_minor - t.outbound_minor), 0)::bigint, now()
FROM settlement_totals t
WHERE t.business_date = sqlc.arg(business_date)::date AND t.currency = sqlc.arg(currency)
ON CONFLICT (business_date, currency) DO UPDATE
SET inbound_minor = EXCLUDED.inbound_minor,
    outbound_minor = EXCLUDED.outbound_minor,
    net_position_minor = EXCLUDED.net_position_minor,
    closed_at = now(), checked_at = now()
RETURNING *;

-- name: DueCycles :many
-- Days whose last session is past its cut-off and whose position is not closed,
-- in every currency that moved and always in the platform's own: a day on
-- which nothing moved is a claim to check too.
WITH ended AS (
    SELECT business_date FROM rail_sessions
    GROUP BY business_date HAVING max(cutoff_at) <= now()
), positions AS (
    SELECT business_date, sqlc.arg(currency)::text AS currency FROM ended
    UNION
    SELECT business_date, currency FROM settlement_totals WHERE business_date IN (SELECT business_date FROM ended)
)
SELECT p.business_date::date AS business_date, p.currency::text AS currency FROM positions p
WHERE NOT EXISTS (
    SELECT 1 FROM settlement_cycles c
    WHERE c.business_date = p.business_date AND c.currency = p.currency)
ORDER BY 1, 2;

-- name: TouchedCycles :many
-- Closed cycles of past days with an instruction written since they were last
-- checked. The hour covers a write that was still uncommitted at that check.
SELECT c.business_date, c.currency FROM settlement_cycles c
WHERE c.business_date < (now() AT TIME ZONE 'UTC')::date
  AND EXISTS (
    SELECT 1 FROM rail_sessions s
    JOIN rail_instructions i ON i.session_id = s.id
    WHERE s.business_date = c.business_date AND i.currency = c.currency
      AND i.updated_at > c.checked_at - interval '1 hour')
ORDER BY c.business_date, c.currency;

-- name: RecheckCycle :one
-- Closes a cycle again if its instructions no longer add up to it. An
-- unchanged cycle keeps its closing time.
UPDATE settlement_cycles c
SET inbound_minor = t.inbound, outbound_minor = t.outbound, net_position_minor = t.inbound - t.outbound,
    closed_at = CASE WHEN (c.inbound_minor, c.outbound_minor) = (t.inbound, t.outbound)
                     THEN c.closed_at ELSE now() END,
    checked_at = now()
FROM (SELECT COALESCE(SUM(inbound_minor), 0)::bigint AS inbound,
             COALESCE(SUM(outbound_minor), 0)::bigint AS outbound
      FROM settlement_totals st
      WHERE st.business_date = sqlc.arg(business_date)::date AND st.currency = sqlc.arg(currency)) t
WHERE c.business_date = sqlc.arg(business_date)::date AND c.currency = sqlc.arg(currency)
RETURNING (c.closed_at = c.checked_at)::boolean AS changed;

-- name: ListSettlementCycles :many
SELECT * FROM settlement_cycles
WHERE closed_at >= sqlc.arg(closed_since)
ORDER BY business_date DESC, currency LIMIT sqlc.arg(row_limit);

-- name: GetSettlementCycle :one
SELECT * FROM settlement_cycles WHERE business_date = $1 AND currency = $2;
