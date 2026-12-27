-- +goose Up
-- The old index left out blocked postings, so the worker, which claims them
-- too, read the whole table every two seconds.
BEGIN;
CREATE INDEX postings_open_idx ON postings (next_attempt_at)
    WHERE status IN ('pending', 'unknown', 'blocked');
DROP INDEX postings_due_idx;
COMMIT;
