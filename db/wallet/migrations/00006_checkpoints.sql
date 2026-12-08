-- +goose Up
-- Stage 6: derivation at scale, without a stored balance (Article II, ADR
-- 0008). A checkpoint is a boundary plus an exact total, written only under
-- the account's lock. It is a cache: an integrity job deletes one that
-- disagrees with the entries, and never repairs it.
BEGIN;

CREATE TABLE balance_checkpoints (
    id               TEXT        PRIMARY KEY,
    account_id       TEXT        NOT NULL REFERENCES accounts (id),
    as_of_created_at TIMESTAMPTZ NOT NULL,   -- boundary: entries strictly after this
    as_of_entry_id   TEXT        NOT NULL,   -- ... and strictly after this id
    balance_minor    BIGINT      NOT NULL,   -- exact balance through the boundary, inclusive
    entry_count      BIGINT      NOT NULL,
    verified_at      TIMESTAMPTZ,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE UNIQUE INDEX balance_checkpoints_account_boundary_uq
    ON balance_checkpoints (account_id, as_of_created_at, as_of_entry_id);

CREATE INDEX balance_checkpoints_latest_idx
    ON balance_checkpoints (account_id, as_of_created_at DESC, as_of_entry_id DESC);

COMMIT;
