-- +goose Up
-- ADR 0011: the hold is captured once the destination applies the transfer,
-- not before it is sent. Each decision is a state of its own, saved before it
-- is acted on, so a worker that dies cannot decide again:
--
--   reserved -> sending -> applied   -> completed   (capture the hold)
--                       -> releasing -> failed      (release the hold)
--
-- debited and compensating remain for sagas that captured first.
BEGIN;

-- The business date the destination settled the transfer on, which the capture
-- carries.
ALTER TABLE transfer_sagas ADD COLUMN value_date DATE;

-- NOT VALID: enforced on every write from now on, without scanning the table
-- under its lock.
ALTER TABLE transfer_sagas DROP CONSTRAINT transfer_sagas_state_chk;
ALTER TABLE transfer_sagas ADD CONSTRAINT transfer_sagas_state_chk CHECK (state IN (
    'received', 'reserved', 'sending', 'applied', 'releasing', 'debited',
    'completed', 'failed', 'compensating', 'resolving'
)) NOT VALID;

-- A transfer that completes has debited its source, and a compensation has a
-- debit to reverse. During a deployment a worker from before this change may
-- resolve a saga that has not captured; this is what stops it completing one.
ALTER TABLE transfer_sagas ADD CONSTRAINT transfer_sagas_captured_chk CHECK (
    state NOT IN ('completed', 'compensating') OR capture_tx_id IS NOT NULL
) NOT VALID;

COMMIT;
