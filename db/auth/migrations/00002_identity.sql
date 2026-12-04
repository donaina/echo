-- +goose Up
-- Stage 4: users, credentials and rotating refresh tokens. Passwords are
-- argon2id strings; refresh tokens are stored as hashes and never as the
-- token itself. A session is a refresh-token family, and its id is what the
-- gateway's revocation denylist keys on.
BEGIN;

CREATE TABLE users (
    id               TEXT        PRIMARY KEY,     -- ULID; the owner_ref wallets use
    email            TEXT        NOT NULL,
    email_normalised TEXT        NOT NULL,        -- lowercased, trimmed
    phone            TEXT,
    role             TEXT        NOT NULL DEFAULT 'customer',
    status           TEXT        NOT NULL DEFAULT 'active',
    email_verified_at TIMESTAMPTZ,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at       TIMESTAMPTZ NOT NULL DEFAULT now(),

    CONSTRAINT users_role_chk CHECK (role IN ('customer', 'operator')),
    CONSTRAINT users_status_chk CHECK (status IN ('pending', 'active', 'locked', 'closed'))
);

CREATE UNIQUE INDEX users_email_uq ON users (email_normalised);

CREATE TABLE credentials (
    user_id         TEXT        PRIMARY KEY REFERENCES users (id),
    password_hash   TEXT        NOT NULL,        -- argon2id, parameters inside the string
    password_set_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    failed_attempts INT         NOT NULL DEFAULT 0,
    locked_until    TIMESTAMPTZ
);

CREATE TABLE refresh_tokens (
    id          TEXT        PRIMARY KEY,
    user_id     TEXT        NOT NULL REFERENCES users (id),
    token_hash  TEXT        NOT NULL,            -- SHA-256 of the opaque token
    family_id   TEXT        NOT NULL,            -- the session: rotation family
    issued_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    expires_at  TIMESTAMPTZ NOT NULL,
    revoked_at  TIMESTAMPTZ,
    replaced_by TEXT,
    user_agent  TEXT,
    ip_hash     TEXT
);

CREATE UNIQUE INDEX refresh_tokens_hash_uq ON refresh_tokens (token_hash);
CREATE INDEX refresh_tokens_family_idx ON refresh_tokens (family_id);
CREATE INDEX refresh_tokens_user_idx ON refresh_tokens (user_id);

COMMIT;
