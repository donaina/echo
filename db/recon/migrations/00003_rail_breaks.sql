-- +goose Up
-- Stage 8: rail disagreements reuse the break lifecycle. Settlement-level
-- differences are critical; the per-instruction kinds are declared for the
-- matching pass that follows certification.
BEGIN;
ALTER TABLE breaks DROP CONSTRAINT breaks_kind_chk;
ALTER TABLE breaks ADD CONSTRAINT breaks_kind_chk CHECK (kind IN (
    'missing-in-core', 'missing-in-payments', 'amount-mismatch', 'duplicate-in-core',
    'rail-settlement-mismatch', 'unmatched-outbound', 'unmatched-inbound', 'duplicate-credit'
));
COMMIT;
