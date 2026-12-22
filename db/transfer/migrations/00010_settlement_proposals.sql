-- +goose Up
-- ADR 0012: what an operator says happened to a transfer the switch cannot
-- explain, and the second operator who agreed. The rows are the record; none
-- is edited once it is closed.
BEGIN;

CREATE TABLE settlement_proposals (
    id          TEXT        PRIMARY KEY,
    transfer_id TEXT        NOT NULL REFERENCES transfer_sagas (id),
    session_id  TEXT        NOT NULL REFERENCES rail_sessions (id),
    outcome     TEXT        NOT NULL,
    reason      TEXT        NOT NULL,
    evidence    TEXT        NOT NULL,
    status      TEXT        NOT NULL DEFAULT 'open',
    proposed_by TEXT        NOT NULL,
    approved_by TEXT,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    closed_at   TIMESTAMPTZ,

    CONSTRAINT settlement_proposals_outcome_chk CHECK (outcome IN ('applied', 'refused')),
    -- superseded: a newer proposal replaced it. overtaken: the switch answered.
    CONSTRAINT settlement_proposals_status_chk
        CHECK (status IN ('open', 'approved', 'superseded', 'overtaken')),
    CONSTRAINT settlement_proposals_approved_chk
        CHECK (status <> 'approved' OR approved_by IS NOT NULL),
    CONSTRAINT settlement_proposals_two_people_chk
        CHECK (approved_by IS NULL OR approved_by <> proposed_by)
);

CREATE UNIQUE INDEX settlement_proposals_open_uq
    ON settlement_proposals (transfer_id) WHERE status = 'open';

COMMIT;
