-- +goose Up
-- One ledger credit per rail instruction, kept by the database. The
-- idempotency key expires after a day and the switch may deliver again after
-- that; this table does not expire. It is written in the same transaction as
-- the credit, so a second credit for an instruction cannot commit.
BEGIN;

CREATE TABLE rail_credits (
    instruction_id TEXT        PRIMARY KEY,
    transaction_id TEXT        NOT NULL REFERENCES transactions (id),
    amount_minor   BIGINT      NOT NULL CHECK (amount_minor > 0),
    currency       TEXT        NOT NULL,
    created_at     TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- Credits booked before this table existed carry their instruction in the
-- transaction's metadata. Where a delivery was booked twice, the earliest
-- stands here and the duplicate is left for reconciliation to find.
INSERT INTO rail_credits (instruction_id, transaction_id, amount_minor, currency, created_at)
SELECT DISTINCT ON (t.metadata->>'source_ref')
       t.metadata->>'source_ref', t.id, -e.delta_minor, e.currency, t.occurred_at
FROM transactions t
JOIN entries e ON e.transaction_id = t.id
JOIN accounts a ON a.id = e.account_id AND a.account_type = 'rail'
WHERE t.operation_type = 'fund-wallet'
  AND e.delta_minor < 0
  AND coalesce(t.metadata->>'source_ref', '') <> ''
ORDER BY t.metadata->>'source_ref', t.occurred_at, t.id
ON CONFLICT DO NOTHING;

COMMIT;
