-- +goose Up
-- Stage 8: the rail's own settlement position, distinct from the core's. Inbound
-- credits debit it, outbound transfers credit it, and its net over a cycle is
-- the position the switch will settle.
BEGIN;

ALTER TABLE accounts DROP CONSTRAINT accounts_type_chk;
ALTER TABLE accounts ADD CONSTRAINT accounts_type_chk
    CHECK (account_type IN ('wallet', 'fee', 'suspense', 'settlement', 'rail'));

INSERT INTO accounts (id, tenant_id, owner_ref, account_type, currency, status) VALUES
    ('01M9RAIL000000000000000001', 't_main', NULL, 'rail', 'NGN', 'active'),
    ('01M9RAIL000000000000000002', 't_main', NULL, 'rail', 'USD', 'active'),
    ('01M9RAIL000000000000000003', 't_main', NULL, 'rail', 'EUR', 'active'),
    ('01M9RAIL000000000000000004', 't_main', NULL, 'rail', 'GBP', 'active')
ON CONFLICT DO NOTHING;

COMMIT;
