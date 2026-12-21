-- +goose Up
-- When a saga entered its current state, so the age of the oldest saga in
-- each state can be reported: one stuck transfer among many that move is
-- still stuck. updated_at cannot say this; every retry touches it.
--
-- A constant-per-statement default adds the column without rewriting the
-- table. Rows that exist now start their clock at this migration: their age
-- reads low, never high.
BEGIN;

ALTER TABLE transfer_sagas
    ADD COLUMN state_entered_at TIMESTAMPTZ NOT NULL DEFAULT now();

COMMIT;
