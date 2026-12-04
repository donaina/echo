package auth

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/donaina/echo/internal/auth/authdb"
)

// Store persists users, credentials and refresh tokens.
type Store struct {
	pool *pgxpool.Pool
	q    *authdb.Queries
}

// NewStore returns a Store over pool.
func NewStore(pool *pgxpool.Pool) *Store {
	return &Store{pool: pool, q: authdb.New(pool)}
}

// CreateUserAndCredential writes a user and their password hash in one
// transaction: a user without a credential cannot log in, and a credential
// without a user points at nothing.
func (s *Store) CreateUserAndCredential(ctx context.Context, u User, passwordHash string) (User, error) {
	var out User
	err := pgx.BeginFunc(ctx, s.pool, func(db pgx.Tx) error {
		q := s.q.WithTx(db)
		row, err := q.CreateUser(ctx, authdb.CreateUserParams{
			ID:              u.ID,
			Email:           u.Email,
			EmailNormalised: u.EmailNormalised,
			Phone:           u.Phone,
			Role:            string(u.Role),
			Status:          string(u.Status),
		})
		if err != nil {
			if isUniqueViolation(err) {
				return ErrEmailTaken
			}
			return err
		}
		if _, err := q.CreateCredential(ctx, authdb.CreateCredentialParams{
			UserID:       row.ID,
			PasswordHash: passwordHash,
		}); err != nil {
			return err
		}
		out = userFromRow(row)
		return nil
	})
	if err != nil {
		return User{}, fmt.Errorf("auth: create user: %w", err)
	}
	return out, nil
}

// UserByEmail finds a user by normalised address.
func (s *Store) UserByEmail(ctx context.Context, normalised string) (User, error) {
	row, err := s.q.GetUserByEmail(ctx, normalised)
	if errors.Is(err, pgx.ErrNoRows) {
		return User{}, ErrUserNotFound
	}
	if err != nil {
		return User{}, fmt.Errorf("auth: get user: %w", err)
	}
	return userFromRow(row), nil
}

// User finds a user by id.
func (s *Store) User(ctx context.Context, id string) (User, error) {
	row, err := s.q.GetUser(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return User{}, ErrUserNotFound
	}
	if err != nil {
		return User{}, fmt.Errorf("auth: get user: %w", err)
	}
	return userFromRow(row), nil
}

// Credential returns the stored hash and lock state for a user.
func (s *Store) Credential(ctx context.Context, userID string) (Credential, error) {
	row, err := s.q.GetCredential(ctx, userID)
	if errors.Is(err, pgx.ErrNoRows) {
		return Credential{}, ErrUserNotFound
	}
	if err != nil {
		return Credential{}, fmt.Errorf("auth: get credential: %w", err)
	}
	return Credential{
		UserID:         row.UserID,
		PasswordHash:   row.PasswordHash,
		FailedAttempts: int(row.FailedAttempts),
		LockedUntil:    tsPtr(row.LockedUntil),
	}, nil
}

// RecordFailedAttempt counts a wrong password and locks after max.
func (s *Store) RecordFailedAttempt(ctx context.Context, userID string, max int, lock time.Duration) error {
	if _, err := s.q.RecordFailedAttempt(ctx, authdb.RecordFailedAttemptParams{
		UserID:      userID,
		MaxFailures: int32(max),
		LockSeconds: int64(lock.Seconds()),
	}); err != nil {
		return fmt.Errorf("auth: record failed attempt: %w", err)
	}
	return nil
}

// ResetFailedAttempts clears the lock after a successful login.
func (s *Store) ResetFailedAttempts(ctx context.Context, userID string) error {
	return s.q.ResetFailedAttempts(ctx, userID)
}

// CreateRefresh writes a refresh token row.
func (s *Store) CreateRefresh(ctx context.Context, t RefreshToken) error {
	_, err := s.q.CreateRefreshToken(ctx, authdb.CreateRefreshTokenParams{
		ID:        t.ID,
		UserID:    t.UserID,
		TokenHash: t.TokenHash,
		FamilyID:  t.FamilyID,
		ExpiresAt: pgtype.Timestamptz{Time: t.ExpiresAt, Valid: true},
		UserAgent: t.UserAgent,
		IpHash:    t.IPHash,
	})
	if err != nil {
		return fmt.Errorf("auth: create refresh token: %w", err)
	}
	return nil
}

// RefreshByHash finds the row a presented refresh token refers to.
func (s *Store) RefreshByHash(ctx context.Context, hash string) (RefreshToken, error) {
	row, err := s.q.GetRefreshTokenByHash(ctx, hash)
	if errors.Is(err, pgx.ErrNoRows) {
		return RefreshToken{}, ErrRefreshNotFound
	}
	if err != nil {
		return RefreshToken{}, fmt.Errorf("auth: get refresh token: %w", err)
	}
	return refreshFromRow(row), nil
}

// Rotate marks old as replaced by newID. It reports false when another
// request already rotated it, which is the reuse signal.
func (s *Store) Rotate(ctx context.Context, oldID, newID string) (bool, error) {
	_, err := s.q.RotateRefreshToken(ctx, authdb.RotateRefreshTokenParams{
		ID:         oldID,
		ReplacedBy: &newID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("auth: rotate refresh token: %w", err)
	}
	return true, nil
}

// RevokeFamily revokes every live token in a session.
func (s *Store) RevokeFamily(ctx context.Context, familyID string) error {
	if err := s.q.RevokeFamily(ctx, familyID); err != nil {
		return fmt.Errorf("auth: revoke family: %w", err)
	}
	return nil
}

// RevokeToken revokes one refresh token.
func (s *Store) RevokeToken(ctx context.Context, id string) error {
	return s.q.RevokeToken(ctx, id)
}

func userFromRow(u authdb.User) User {
	return User{
		ID:              u.ID,
		Email:           u.Email,
		EmailNormalised: u.EmailNormalised,
		Phone:           u.Phone,
		Role:            Role(u.Role),
		Status:          Status(u.Status),
		CreatedAt:       u.CreatedAt.Time,
	}
}

func refreshFromRow(r authdb.RefreshToken) RefreshToken {
	return RefreshToken{
		ID:         r.ID,
		UserID:     r.UserID,
		TokenHash:  r.TokenHash,
		FamilyID:   r.FamilyID,
		IssuedAt:   r.IssuedAt.Time,
		ExpiresAt:  r.ExpiresAt.Time,
		RevokedAt:  tsPtr(r.RevokedAt),
		ReplacedBy: r.ReplacedBy,
	}
}

func tsPtr(t pgtype.Timestamptz) *time.Time {
	if !t.Valid {
		return nil
	}
	return &t.Time
}
