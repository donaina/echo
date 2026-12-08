-- +goose Up
-- Stage 9: a dispute is a case linked to facts, not a money movement. It is
-- registered by the back office and never edits the ledger (Article IV).
BEGIN;

CREATE TABLE disputes (
    id              TEXT        PRIMARY KEY,
    tenant_id       TEXT        NOT NULL,
    case_ref        TEXT        NOT NULL,
    user_id         TEXT        NOT NULL,
    transaction_ids TEXT[]      NOT NULL,
    reason          TEXT        NOT NULL,
    status          TEXT        NOT NULL DEFAULT 'open',
    opened_by       TEXT        NOT NULL,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT now(),

    CONSTRAINT disputes_status_chk CHECK (status IN ('open', 'investigating', 'resolved'))
);

CREATE UNIQUE INDEX disputes_case_ref_uq ON disputes (tenant_id, case_ref);
CREATE INDEX disputes_user_idx ON disputes (user_id);

CREATE TABLE audit_log (
    id      TEXT        PRIMARY KEY,
    actor   TEXT        NOT NULL,
    action  TEXT        NOT NULL,
    subject TEXT        NOT NULL,
    detail  JSONB       NOT NULL DEFAULT '{}',
    at      TIMESTAMPTZ NOT NULL DEFAULT now()
);

COMMIT;
