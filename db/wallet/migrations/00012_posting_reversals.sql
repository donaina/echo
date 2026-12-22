-- +goose Up
-- Captures now post to the core, so the reversal of one must too. A reversal
-- names the posting it undoes, and is canceled when the core never booked it.
BEGIN;

ALTER TABLE postings ADD COLUMN reverses_reference TEXT REFERENCES postings (reference_number);

ALTER TABLE postings DROP CONSTRAINT postings_status_chk;
ALTER TABLE postings ADD CONSTRAINT postings_status_chk CHECK (status IN (
    'pending', 'posted', 'rejected', 'unknown', 'blocked',
    'resolved-posted', 'resolved-rejected', 'canceled'
));

-- One posting per transaction, and the way a reversal finds the original's.
CREATE UNIQUE INDEX postings_transaction_uq ON postings (transaction_id);

COMMIT;
