-- name: RecordRailCredit :execrows
INSERT INTO rail_credits (instruction_id, transaction_id, amount_minor, currency)
VALUES ($1, $2, $3, $4)
ON CONFLICT (instruction_id) DO NOTHING;

-- name: GetRailCredit :one
SELECT * FROM rail_credits WHERE instruction_id = $1;

-- name: SuspenseCreditsSince :one
SELECT count(*)::bigint FROM entries e
JOIN accounts a ON a.id = e.account_id
WHERE a.account_type = 'suspense' AND e.delta_minor > 0 AND e.created_at >= $1;
