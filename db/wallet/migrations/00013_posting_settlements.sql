-- +goose Up
-- ADR 0013: how operators settled a posting the core refused. The rows are the
-- record; none is edited once it is closed.
BEGIN;

CREATE TABLE posting_settlements (
    id             TEXT        PRIMARY KEY,
    posting_id     TEXT        NOT NULL REFERENCES postings (id),
    outcome        TEXT        NOT NULL,
    reason         TEXT        NOT NULL,
    evidence       TEXT        NOT NULL,
    status         TEXT        NOT NULL,
    proposed_by    TEXT        NOT NULL,
    approved_by    TEXT,
    transaction_id TEXT,       -- the reversal, once there is one
    created_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    closed_at      TIMESTAMPTZ,

    CONSTRAINT posting_settlements_outcome_chk CHECK (outcome IN ('booked', 'reverse')),
    -- superseded: a newer proposal replaced it. overtaken: the core booked it.
    CONSTRAINT posting_settlements_status_chk
        CHECK (status IN ('open', 'settled', 'superseded', 'overtaken')),
    CONSTRAINT posting_settlements_reversed_chk
        CHECK (NOT (outcome = 'reverse' AND status = 'settled')
               OR (approved_by IS NOT NULL AND transaction_id IS NOT NULL)),
    CONSTRAINT posting_settlements_two_people_chk
        CHECK (approved_by IS NULL OR approved_by <> proposed_by)
);

CREATE UNIQUE INDEX posting_settlements_open_uq
    ON posting_settlements (posting_id) WHERE status = 'open';
CREATE INDEX postings_refused_idx ON postings (account_id)
    WHERE status IN ('rejected', 'resolved-rejected');

COMMIT;
