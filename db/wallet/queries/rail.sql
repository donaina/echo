-- name: RecordRailCredit :execrows
INSERT INTO rail_credits (instruction_id, transaction_id, amount_minor, currency)
VALUES ($1, $2, $3, $4)
ON CONFLICT (instruction_id) DO NOTHING;

-- name: GetRailCredit :one
SELECT * FROM rail_credits WHERE instruction_id = $1;
