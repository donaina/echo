-- +goose Up
-- The switch's reference for its answer to "who owns this account?", asked
-- before any money moves and kept for the instruction's lifetime: the send
-- names it, and does not ask again. The account holder's name is not kept;
-- it is personal data, and the send needs only the reference.
BEGIN;

CREATE TABLE name_enquiries (
    transfer_id TEXT        PRIMARY KEY REFERENCES transfer_sagas (id),
    enquiry_ref TEXT        NOT NULL,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

COMMIT;
