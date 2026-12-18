-- +goose Up
-- Two break kinds the stage document requires and the runs never opened: a
-- posting the core refused, and one it never answered.
BEGIN;

ALTER TABLE breaks DROP CONSTRAINT breaks_kind_chk;
ALTER TABLE breaks ADD CONSTRAINT breaks_kind_chk CHECK (kind IN (
    'missing-in-core', 'missing-in-payments', 'amount-mismatch', 'duplicate-in-core',
    'rail-settlement-mismatch', 'unmatched-outbound', 'unmatched-inbound', 'duplicate-credit',
    'posting-rejected', 'unknown-stale'
));

COMMIT;
