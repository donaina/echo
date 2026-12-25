-- +goose Up
-- A day's settlement can change after its cycle is closed: an inbound payment
-- is delivered late, or an unknown transfer turns out to have been applied.
-- The cycle is compared with its instructions again whenever one is touched.
BEGIN;

-- What the switch settles, by day: the one place that says which instructions
-- count. An inbound credit held in suspense moved money too: the switch
-- delivered it, and only the account it landed in differs.
CREATE VIEW settlement_totals AS
SELECT s.business_date, i.currency,
       COALESCE(SUM(i.amount_minor) FILTER (WHERE i.direction = 'inbound'), 0)::bigint AS inbound_minor,
       COALESCE(SUM(i.amount_minor) FILTER (WHERE i.direction = 'outbound'), 0)::bigint AS outbound_minor
FROM rail_instructions i
JOIN rail_sessions s ON s.id = i.session_id
WHERE i.status = 'applied' OR (i.direction = 'inbound' AND i.status = 'suspense')
GROUP BY s.business_date, i.currency;

-- Cycles that exist now have never been checked.
ALTER TABLE settlement_cycles ADD COLUMN checked_at TIMESTAMPTZ NOT NULL DEFAULT '-infinity';

CREATE INDEX rail_instructions_touched_idx ON rail_instructions (session_id, updated_at);

COMMIT;
