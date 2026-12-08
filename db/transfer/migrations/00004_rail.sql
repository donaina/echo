-- +goose Up
-- Stage 8: rail sessions, instructions in both directions, and the settlement
-- cycles the switch holds us to. An instruction's identity at the rail is the
-- pair (session, instruction id) — the dedupe key for inbound deliveries.
BEGIN;

CREATE TABLE rail_sessions (
    id            TEXT        PRIMARY KEY,   -- nip-<business date>
    business_date DATE        NOT NULL,
    opened_at     TIMESTAMPTZ NOT NULL,
    cutoff_at     TIMESTAMPTZ NOT NULL,
    closed_at     TIMESTAMPTZ,
    state         TEXT        NOT NULL DEFAULT 'open',

    CONSTRAINT rail_sessions_state_chk CHECK (state IN ('open', 'closed'))
);

CREATE TABLE rail_instructions (
    id                  TEXT        PRIMARY KEY,
    session_id          TEXT        NOT NULL REFERENCES rail_sessions (id),
    direction           TEXT        NOT NULL,
    instruction_id      TEXT        NOT NULL,
    reference_number    TEXT        NOT NULL DEFAULT '',
    account_id          TEXT        NOT NULL DEFAULT '',
    destination_account TEXT        NOT NULL DEFAULT '',
    amount_minor        BIGINT      NOT NULL CHECK (amount_minor > 0),
    currency            TEXT        NOT NULL,
    status              TEXT        NOT NULL,
    rail_ref            TEXT,
    code                TEXT,
    detail              TEXT,
    created_at          TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at          TIMESTAMPTZ NOT NULL DEFAULT now(),

    CONSTRAINT rail_instructions_direction_chk CHECK (direction IN ('outbound', 'inbound')),
    CONSTRAINT rail_instructions_status_chk CHECK (status IN (
        'applied', 'rejected', 'unknown', 'suspense'
    ))
);

-- One instruction per session, per direction: a duplicate inbound delivery
-- hits this index and credits nothing.
CREATE UNIQUE INDEX rail_instructions_identity_uq
    ON rail_instructions (session_id, direction, instruction_id);

CREATE INDEX rail_instructions_day_idx ON rail_instructions (session_id, status);

CREATE TABLE settlement_cycles (
    id                 TEXT        PRIMARY KEY,
    business_date      DATE        NOT NULL,
    currency           TEXT        NOT NULL,
    inbound_minor      BIGINT      NOT NULL DEFAULT 0,
    outbound_minor     BIGINT      NOT NULL DEFAULT 0,
    net_position_minor BIGINT      NOT NULL DEFAULT 0,
    status             TEXT        NOT NULL DEFAULT 'closed',
    closed_at          TIMESTAMPTZ NOT NULL DEFAULT now(),

    CONSTRAINT settlement_cycles_status_chk CHECK (status IN ('open', 'closed'))
);

CREATE UNIQUE INDEX settlement_cycles_day_uq
    ON settlement_cycles (business_date, currency);

COMMIT;
