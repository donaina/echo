-- +goose Up
-- Stage 5: partner subscriptions, one delivery per event per subscription, and
-- the audit trail for operator actions. The signing secret is stored
-- encrypted; it is shown once, at creation.
BEGIN;

CREATE TABLE subscriptions (
    id                TEXT        PRIMARY KEY,
    tenant_id         TEXT        NOT NULL,
    owner_ref         TEXT        NOT NULL,   -- partner identity; operator-created this stage
    url               TEXT        NOT NULL,
    event_types       TEXT[]      NOT NULL,
    secret_ciphertext TEXT        NOT NULL,
    status            TEXT        NOT NULL DEFAULT 'active',
    created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at        TIMESTAMPTZ NOT NULL DEFAULT now(),

    CONSTRAINT subscriptions_status_chk CHECK (status IN ('active', 'paused', 'disabled'))
);

CREATE INDEX subscriptions_owner_idx ON subscriptions (owner_ref);

CREATE TABLE deliveries (
    id              TEXT        PRIMARY KEY,
    subscription_id TEXT        NOT NULL REFERENCES subscriptions (id),
    event_id        TEXT        NOT NULL,
    event_type      TEXT        NOT NULL,
    payload         JSONB       NOT NULL,
    status          TEXT        NOT NULL DEFAULT 'pending',
    attempts        INT         NOT NULL DEFAULT 0,
    next_attempt_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    last_status     INT,
    last_error      TEXT,
    delivered_at    TIMESTAMPTZ,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),

    CONSTRAINT deliveries_status_chk CHECK (status IN ('pending', 'delivered', 'dead')),
    -- One delivery per event per subscription, however many times it arrives.
    CONSTRAINT deliveries_event_uq UNIQUE (subscription_id, event_id)
);

CREATE INDEX deliveries_due_idx
    ON deliveries (next_attempt_at) WHERE status = 'pending';

CREATE TABLE inbox (
    consumer_name TEXT        NOT NULL,
    event_id      TEXT        NOT NULL,
    processed_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (consumer_name, event_id)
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
