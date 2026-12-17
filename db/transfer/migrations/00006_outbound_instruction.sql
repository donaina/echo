-- +goose Up
-- An outbound instruction id is the transfer's own, so it is sent once, in one
-- session. A retry looks it up without knowing which session that was.
BEGIN;

CREATE UNIQUE INDEX rail_instructions_outbound_uq
    ON rail_instructions (instruction_id) WHERE direction = 'outbound';

COMMIT;
