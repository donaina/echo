-- +goose Up
-- Stage 9, seam C: the back office reads the platform's events, never its
-- tables. This projection is derived, rebuildable, and allowed to lag; it is
-- not a source of truth.
BEGIN;

CREATE TABLE proj_events (
    cursor         BIGSERIAL   PRIMARY KEY,
    event_id       TEXT        NOT NULL UNIQUE,
    type           TEXT        NOT NULL,
    occurred_at    TIMESTAMPTZ NOT NULL,
    tenant_id      TEXT        NOT NULL,
    correlation_id TEXT        NOT NULL,
    causation_id   TEXT,
    partition_key  TEXT        NOT NULL,
    schema_ref     TEXT        NOT NULL,
    payload        JSONB       NOT NULL,
    ingested_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX proj_events_type_idx ON proj_events (type, cursor);
CREATE INDEX proj_events_partition_idx ON proj_events (partition_key, cursor);

CREATE TABLE inbox (
    consumer_name TEXT        NOT NULL,
    event_id      TEXT        NOT NULL,
    processed_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (consumer_name, event_id)
);

COMMIT;
