-- +goose Up
-- Stage 5: delivery state, the consumer's inbox, and the channel preferences
-- a transactional message ignores.
BEGIN;

CREATE TABLE inbox (
    consumer_name TEXT        NOT NULL,
    event_id      TEXT        NOT NULL,
    processed_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (consumer_name, event_id)
);

CREATE TABLE notifications (
    id              TEXT        PRIMARY KEY,
    tenant_id       TEXT        NOT NULL,
    user_id         TEXT        NOT NULL,   -- the auth user id, and nothing else
    channel         TEXT        NOT NULL,
    template        TEXT        NOT NULL,
    payload         JSONB       NOT NULL DEFAULT '{}',   -- template parameters, no secrets
    status          TEXT        NOT NULL DEFAULT 'pending',
    attempts        INT         NOT NULL DEFAULT 0,
    next_attempt_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    provider_ref    TEXT,
    last_error      TEXT,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT now(),

    CONSTRAINT notifications_channel_chk CHECK (channel IN ('email', 'sms')),
    CONSTRAINT notifications_status_chk CHECK (status IN ('pending', 'sent', 'dead'))
);

-- The worker claims only what is due and not finished.
CREATE INDEX notifications_due_idx
    ON notifications (next_attempt_at) WHERE status = 'pending';

CREATE TABLE preferences (
    user_id    TEXT        NOT NULL,
    channel    TEXT        NOT NULL,
    opted_out  BOOLEAN     NOT NULL DEFAULT false,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (user_id, channel)
);

COMMIT;
