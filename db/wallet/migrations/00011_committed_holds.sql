-- +goose Up
-- A hold is committed before its transfer's instruction may be sent (ADR
-- 0011). From then on only the saga ends it: time does not, because a hold
-- that lapsed while the outcome was unknown would let the customer spend money
-- the switch goes on to pay out.
BEGIN;

ALTER TABLE holds ADD COLUMN committed_at TIMESTAMPTZ;

COMMIT;
