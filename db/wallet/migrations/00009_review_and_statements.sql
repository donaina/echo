-- +goose Up
-- Stage 9: the back office's two wallet commands (a review hold, a statement)
-- and the audit record every command leaves (Article XI).
BEGIN;

ALTER TABLE holds ADD COLUMN kind TEXT NOT NULL DEFAULT 'saga';
ALTER TABLE holds ADD CONSTRAINT holds_kind_chk CHECK (kind IN ('saga', 'review'));

CREATE TABLE statements (
    id         TEXT        PRIMARY KEY,
    account_id TEXT        NOT NULL REFERENCES accounts (id),
    from_date  DATE        NOT NULL,
    to_date    DATE        NOT NULL,
    status     TEXT        NOT NULL DEFAULT 'pending',
    path       TEXT,
    totals     JSONB       NOT NULL DEFAULT '{}',
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),

    CONSTRAINT statements_status_chk CHECK (status IN ('pending', 'ready', 'failed'))
);

CREATE TABLE audit_log (
    id      TEXT        PRIMARY KEY,
    actor   TEXT        NOT NULL,
    action  TEXT        NOT NULL,
    subject TEXT        NOT NULL,
    detail  JSONB       NOT NULL DEFAULT '{}',
    at      TIMESTAMPTZ NOT NULL DEFAULT now()
);

COMMIT;
