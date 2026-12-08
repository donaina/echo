-- +goose Up
-- Stage 8: the rail settlement run is a run kind of its own.
BEGIN;
ALTER TABLE recon_runs DROP CONSTRAINT recon_runs_kind_chk;
ALTER TABLE recon_runs ADD CONSTRAINT recon_runs_kind_chk
    CHECK (kind IN ('core-daily', 'core-intraday', 'ledger-integrity', 'rail-daily', 'rail-intraday'));
COMMIT;
