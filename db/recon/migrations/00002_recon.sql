-- +goose Up
-- Stage 7: reconciliation runs, the breaks they open, and the evidence trail
-- of every break transition. recon owns no money and no ledger row; it reads
-- postings over the wire and the core's statement from the adapter.
BEGIN;

CREATE TABLE recon_runs (
    id                 TEXT        PRIMARY KEY,
    kind               TEXT        NOT NULL,
    business_date      DATE        NOT NULL,
    currency           TEXT        NOT NULL,
    status             TEXT        NOT NULL DEFAULT 'running',
    started_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    finished_at        TIMESTAMPTZ,
    matched            INT         NOT NULL DEFAULT 0,
    unmatched_payments INT         NOT NULL DEFAULT 0,
    unmatched_core     INT         NOT NULL DEFAULT 0,
    unexplained        INT         NOT NULL DEFAULT 0,
    summary            JSONB       NOT NULL DEFAULT '{}',

    CONSTRAINT recon_runs_kind_chk CHECK (kind IN ('core-daily', 'core-intraday', 'ledger-integrity')),
    CONSTRAINT recon_runs_status_chk CHECK (status IN ('running', 'succeeded', 'failed'))
);

CREATE INDEX recon_runs_recent_idx ON recon_runs (kind, business_date DESC, started_at DESC);

CREATE TABLE breaks (
    id               TEXT        PRIMARY KEY,
    run_id           TEXT        NOT NULL REFERENCES recon_runs (id),
    kind             TEXT        NOT NULL,
    severity         TEXT        NOT NULL,
    account_ref      TEXT        NOT NULL DEFAULT '',
    reference_number TEXT        NOT NULL DEFAULT '',
    amount_minor     BIGINT      NOT NULL DEFAULT 0,
    currency         TEXT        NOT NULL DEFAULT '',
    status           TEXT        NOT NULL DEFAULT 'open',
    assigned_to      TEXT,
    opened_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    resolved_at      TIMESTAMPTZ,
    evidence         JSONB       NOT NULL DEFAULT '{}',

    CONSTRAINT breaks_kind_chk CHECK (kind IN (
        'missing-in-core', 'missing-in-payments', 'amount-mismatch', 'duplicate-in-core'
    )),
    CONSTRAINT breaks_severity_chk CHECK (severity IN ('low', 'medium', 'high', 'critical')),
    CONSTRAINT breaks_status_chk CHECK (status IN ('open', 'assigned', 'resolved')),
    CONSTRAINT breaks_resolved_chk CHECK (status <> 'resolved' OR resolved_at IS NOT NULL)
);

-- One open break per fact: a nightly run must not pile up duplicates of the
-- same disagreement.
CREATE UNIQUE INDEX breaks_open_uq
    ON breaks (kind, reference_number, currency) WHERE status <> 'resolved';

CREATE TABLE break_events (
    id          TEXT        PRIMARY KEY,
    break_id    TEXT        NOT NULL REFERENCES breaks (id),
    at          TIMESTAMPTZ NOT NULL DEFAULT now(),
    actor       TEXT        NOT NULL,
    from_status TEXT        NOT NULL DEFAULT '',
    to_status   TEXT        NOT NULL,
    note        TEXT        NOT NULL DEFAULT '',
    evidence    JSONB       NOT NULL DEFAULT '{}'
);

CREATE INDEX break_events_break_idx ON break_events (break_id, at);

COMMIT;
