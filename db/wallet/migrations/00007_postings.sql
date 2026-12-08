-- +goose Up
-- Stage 7: every money operation the core must book becomes a posting — a
-- business operation with a stable reference number, retried until the core
-- acknowledges it. The platform sends what happened, never general-ledger legs
-- (ADR 0006).
BEGIN;

CREATE TABLE account_mappings (
    payments_account_id TEXT        PRIMARY KEY REFERENCES accounts (id),
    core_account_ref    TEXT        NOT NULL,
    core_product        TEXT        NOT NULL DEFAULT '',
    status              TEXT        NOT NULL DEFAULT 'active',
    created_at          TIMESTAMPTZ NOT NULL DEFAULT now(),

    CONSTRAINT account_mappings_status_chk CHECK (status IN ('active', 'disabled'))
);

CREATE TABLE postings (
    id               TEXT        PRIMARY KEY,
    transaction_id   TEXT        NOT NULL,
    tenant_id        TEXT        NOT NULL,
    operation_type   TEXT        NOT NULL,
    account_id       TEXT        NOT NULL REFERENCES accounts (id),
    core_account_ref TEXT        NOT NULL,
    amount_minor     BIGINT      NOT NULL CHECK (amount_minor > 0),
    currency         TEXT        NOT NULL,
    value_date       DATE        NOT NULL,
    reference_number TEXT        NOT NULL,
    status           TEXT        NOT NULL DEFAULT 'pending',
    attempts         INT         NOT NULL DEFAULT 0,
    next_attempt_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    core_ref         TEXT,
    last_error       TEXT,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at       TIMESTAMPTZ NOT NULL DEFAULT now(),

    CONSTRAINT postings_status_chk CHECK (status IN (
        'pending', 'posted', 'rejected', 'unknown', 'blocked',
        'resolved-posted', 'resolved-rejected'
    )),
    CONSTRAINT postings_transaction_fk
        FOREIGN KEY (transaction_id, tenant_id) REFERENCES transactions (id, tenant_id)
);

-- The reference number is the key the core stores and reconciliation matches
-- on: generated once, never regenerated.
CREATE UNIQUE INDEX postings_reference_uq ON postings (reference_number);
CREATE INDEX postings_due_idx ON postings (next_attempt_at)
    WHERE status IN ('pending', 'unknown');
CREATE INDEX postings_value_date_idx ON postings (value_date, status);

COMMIT;
