-- name: CreateUser :one
INSERT INTO users (id, email, email_normalised, phone, role, status)
VALUES ($1, $2, $3, $4, $5, $6)
RETURNING *;

-- name: GetUserByEmail :one
SELECT * FROM users WHERE email_normalised = $1;

-- name: GetUser :one
SELECT * FROM users WHERE id = $1;

-- name: SetUserStatus :exec
UPDATE users SET status = $2, updated_at = now() WHERE id = $1;

-- name: CreateCredential :one
INSERT INTO credentials (user_id, password_hash) VALUES ($1, $2)
RETURNING *;

-- name: GetCredential :one
SELECT * FROM credentials WHERE user_id = $1;

-- name: RecordFailedAttempt :one
UPDATE credentials
SET failed_attempts = failed_attempts + 1,
    locked_until = CASE WHEN failed_attempts + 1 >= sqlc.arg(max_failures)
                        THEN now() + (sqlc.arg(lock_seconds)::bigint * interval '1 second')
                        ELSE locked_until END
WHERE user_id = sqlc.arg(user_id)
RETURNING *;

-- name: ResetFailedAttempts :exec
UPDATE credentials SET failed_attempts = 0, locked_until = NULL WHERE user_id = $1;

-- name: CreateRefreshToken :one
INSERT INTO refresh_tokens (id, user_id, token_hash, family_id, expires_at, user_agent, ip_hash)
VALUES (sqlc.arg(id), sqlc.arg(user_id), sqlc.arg(token_hash), sqlc.arg(family_id),
        sqlc.arg(expires_at), sqlc.arg(user_agent), sqlc.arg(ip_hash))
RETURNING *;

-- name: GetRefreshTokenByHash :one
SELECT * FROM refresh_tokens WHERE token_hash = $1;

-- name: RotateRefreshToken :one
UPDATE refresh_tokens SET replaced_by = $2, revoked_at = now()
WHERE id = $1 AND revoked_at IS NULL
RETURNING *;

-- name: RevokeFamily :exec
UPDATE refresh_tokens SET revoked_at = now()
WHERE family_id = $1 AND revoked_at IS NULL;

-- name: RevokeToken :exec
UPDATE refresh_tokens SET revoked_at = now() WHERE id = $1 AND revoked_at IS NULL;
