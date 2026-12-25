package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/oklog/ulid/v2"
)

// ErrUserNotFound and ErrRefreshNotFound are internal signals, never returned
// to a caller as such: a login says "invalid credentials" either way.
var (
	ErrUserNotFound    = errors.New("user not found")
	ErrRefreshNotFound = errors.New("refresh token not found")
	ErrEmailTaken      = errors.New("email is already registered")
)

// ErrInvalidCredentials is the single answer to every failed login: the same
// answer for an unknown address, a wrong password and a revoked session.
var ErrInvalidCredentials = errors.New("invalid email or password")

// Role is the two roles this release has, and no more.
type Role string

const (
	RoleCustomer Role = "customer"
	RoleOperator Role = "operator"
)

// Status is the user lifecycle.
type Status string

const (
	StatusPending Status = "pending"
	StatusActive  Status = "active"
	StatusLocked  Status = "locked"
	StatusClosed  Status = "closed"
)

// Scopes are the permissions a token carries. A customer's are deliberately
// few: `wallet:read` means "read any wallet", so it belongs to the operator.
// A customer reads and debits the wallets the wallet service finds they own,
// and that check is made against the account row, not against a scope.
func Scopes(r Role) []string {
	switch r {
	case RoleOperator:
		return []string{
			"wallet:read", "wallet:write", "transfer:create", "transfer:read",
			"command:execute", "transfer:settle", "posting:settle", "dispute:register", "statement:request",
			"feed:read", "recon:read", "recon:resolve",
		}
	default:
		return []string{"transfer:create"}
	}
}

// User is a person or an operator.
type User struct {
	ID              string
	Email           string
	EmailNormalised string
	Phone           *string
	Role            Role
	Status          Status
	CreatedAt       time.Time
}

// Credential is the password half of a user.
type Credential struct {
	UserID         string
	PasswordHash   string
	FailedAttempts int
	LockedUntil    *time.Time
}

// RefreshToken is one member of a session's rotation family.
type RefreshToken struct {
	ID         string
	UserID     string
	TokenHash  string
	FamilyID   string
	IssuedAt   time.Time
	ExpiresAt  time.Time
	RevokedAt  *time.Time
	ReplacedBy *string
	UserAgent  *string
	IPHash     *string
}

// Session is what a successful login or refresh returns.
type Session struct {
	AccessToken string
	Refresh     string
	ExpiresIn   time.Duration
	SessionID   string
	User        User
}

// Service is the identity domain.
type Service struct {
	store    *Store
	keys     *Keyset
	denylist *Denylist

	AccessTTL   time.Duration
	RefreshTTL  time.Duration
	MaxFailures int
	LockFor     time.Duration
	now         func() time.Time
}

// NewService returns a Service.
func NewService(store *Store, keys *Keyset, denylist *Denylist) *Service {
	return &Service{
		store:       store,
		keys:        keys,
		denylist:    denylist,
		AccessTTL:   15 * time.Minute,
		RefreshTTL:  30 * 24 * time.Hour,
		MaxFailures: 5,
		LockFor:     15 * time.Minute,
		now:         time.Now,
	}
}

// NormaliseEmail is the one place an address is lowercased and trimmed.
func NormaliseEmail(email string) string {
	return strings.ToLower(strings.TrimSpace(email))
}

// Register creates a customer and their credential.
func (s *Service) Register(ctx context.Context, email, password string) (User, error) {
	email = strings.TrimSpace(email)
	normalised := NormaliseEmail(email)
	if !plausibleEmail(normalised) {
		return User{}, fmt.Errorf("email must look like name@example.com")
	}
	if err := ValidatePassword(password); err != nil {
		return User{}, err
	}
	hash, err := HashPassword(password)
	if err != nil {
		return User{}, err
	}
	return s.store.CreateUserAndCredential(ctx, User{
		ID:              ulid.Make().String(),
		Email:           email,
		EmailNormalised: normalised,
		Role:            RoleCustomer,
		Status:          StatusActive,
	}, hash)
}

// CreateOperator seeds an operator account. It is called by the binary's
// seed flag, not by any HTTP route.
func (s *Service) CreateOperator(ctx context.Context, email, password string) (User, error) {
	normalised := NormaliseEmail(email)
	if !plausibleEmail(normalised) {
		return User{}, fmt.Errorf("email must look like name@example.com")
	}
	if err := ValidatePassword(password); err != nil {
		return User{}, err
	}
	hash, err := HashPassword(password)
	if err != nil {
		return User{}, err
	}
	return s.store.CreateUserAndCredential(ctx, User{
		ID:              ulid.Make().String(),
		Email:           strings.TrimSpace(email),
		EmailNormalised: normalised,
		Role:            RoleOperator,
		Status:          StatusActive,
	}, hash)
}

// Login verifies a password and opens a session. It answers identically for
// an unknown address and a wrong password, and does the same work for both.
func (s *Service) Login(ctx context.Context, email, password, userAgent, ipHash string) (Session, error) {
	normalised := NormaliseEmail(email)
	user, err := s.store.UserByEmail(ctx, normalised)
	if errors.Is(err, ErrUserNotFound) {
		VerifyPassword(dummyHash, password)
		return Session{}, ErrInvalidCredentials
	}
	if err != nil {
		return Session{}, err
	}

	cred, err := s.store.Credential(ctx, user.ID)
	if errors.Is(err, ErrUserNotFound) {
		VerifyPassword(dummyHash, password)
		return Session{}, ErrInvalidCredentials
	}
	if err != nil {
		return Session{}, err
	}
	if user.Status != StatusActive {
		return Session{}, ErrInvalidCredentials
	}
	if cred.LockedUntil != nil && cred.LockedUntil.After(s.now()) {
		return Session{}, ErrInvalidCredentials
	}
	if !VerifyPassword(cred.PasswordHash, password) {
		if err := s.store.RecordFailedAttempt(ctx, user.ID, s.MaxFailures, s.LockFor); err != nil {
			return Session{}, err
		}
		return Session{}, ErrInvalidCredentials
	}
	if err := s.store.ResetFailedAttempts(ctx, user.ID); err != nil {
		return Session{}, err
	}
	return s.openSession(ctx, user, userAgent, ipHash)
}

// Refresh rotates a refresh token. Presenting one that was already rotated
// revokes the whole family: a stolen token is detectable, not silent.
func (s *Service) Refresh(ctx context.Context, presented, userAgent, ipHash string) (Session, error) {
	row, err := s.store.RefreshByHash(ctx, hashToken(presented))
	if errors.Is(err, ErrRefreshNotFound) {
		return Session{}, ErrInvalidCredentials
	}
	if err != nil {
		return Session{}, err
	}
	if row.RevokedAt != nil {
		// Reuse of a rotated or revoked token: assume theft, end the session.
		if err := s.store.RevokeFamily(ctx, row.FamilyID); err != nil {
			return Session{}, err
		}
		if s.denylist != nil {
			_ = s.denylist.Deny(ctx, row.FamilyID, s.AccessTTL)
		}
		return Session{}, ErrInvalidCredentials
	}
	if !row.ExpiresAt.After(s.now()) {
		return Session{}, ErrInvalidCredentials
	}

	newID := ulid.Make().String()
	rotated, err := s.store.Rotate(ctx, row.ID, newID)
	if err != nil {
		return Session{}, err
	}
	if !rotated {
		// Another request rotated it first: treat it as reuse too.
		if err := s.store.RevokeFamily(ctx, row.FamilyID); err != nil {
			return Session{}, err
		}
		return Session{}, ErrInvalidCredentials
	}

	user, err := s.store.User(ctx, row.UserID)
	if err != nil {
		return Session{}, err
	}
	if user.Status != StatusActive {
		return Session{}, ErrInvalidCredentials
	}

	refresh, err := s.issueRefresh(ctx, user.ID, row.FamilyID, newID, userAgent, ipHash)
	if err != nil {
		return Session{}, err
	}
	access, err := s.keys.Issue(user.ID, row.FamilyID, Scopes(user.Role), s.AccessTTL)
	if err != nil {
		return Session{}, err
	}
	return Session{
		AccessToken: access,
		Refresh:     refresh,
		ExpiresIn:   s.AccessTTL,
		SessionID:   row.FamilyID,
		User:        user,
	}, nil
}

// Logout revokes the session behind an access token and denies it at the
// gateway immediately rather than when the token expires.
func (s *Service) Logout(ctx context.Context, accessToken string) error {
	claims, err := s.keys.Verify(accessToken)
	if err != nil {
		// An unverifiable token has no session to end; say nothing more.
		return nil
	}
	if err := s.store.RevokeFamily(ctx, claims.SessionID); err != nil {
		return err
	}
	if s.denylist != nil {
		remaining := time.Until(claims.ExpiresAt.Time)
		if remaining > 0 {
			_ = s.denylist.Deny(ctx, claims.SessionID, remaining)
		}
	}
	return nil
}

// Introspect reports whether a token is live, for services that need the
// current session state.
func (s *Service) Introspect(ctx context.Context, accessToken string) (IntrospectResult, error) {
	claims, err := s.keys.Verify(accessToken)
	if err != nil {
		return IntrospectResult{Active: false}, nil
	}
	if s.denylist != nil {
		denied, err := s.denylist.Denied(ctx, claims.SessionID)
		if err != nil {
			return IntrospectResult{}, err
		}
		if denied {
			return IntrospectResult{Active: false}, nil
		}
	}
	return IntrospectResult{
		Active:    true,
		Subject:   claims.Subject,
		SessionID: claims.SessionID,
		Scope:     claims.Scope,
		ExpiresAt: claims.ExpiresAt.Time,
	}, nil
}

// User answers "who is this?", for the services that need an address and own
// no copy of it.
func (s *Service) User(ctx context.Context, id string) (User, error) {
	return s.store.User(ctx, id)
}

// IntrospectResult is the answer to "is this token live?".
type IntrospectResult struct {
	Active    bool
	Subject   string
	SessionID string
	Scope     []string
	ExpiresAt time.Time
}

func (s *Service) openSession(ctx context.Context, user User, userAgent, ipHash string) (Session, error) {
	familyID := ulid.Make().String()
	refresh, err := s.issueRefresh(ctx, user.ID, familyID, ulid.Make().String(), userAgent, ipHash)
	if err != nil {
		return Session{}, err
	}
	access, err := s.keys.Issue(user.ID, familyID, Scopes(user.Role), s.AccessTTL)
	if err != nil {
		return Session{}, err
	}
	return Session{
		AccessToken: access,
		Refresh:     refresh,
		ExpiresIn:   s.AccessTTL,
		SessionID:   familyID,
		User:        user,
	}, nil
}

func (s *Service) issueRefresh(ctx context.Context, userID, familyID, id, userAgent, ipHash string) (string, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("auth: refresh token: %w", err)
	}
	token := base64.RawURLEncoding.EncodeToString(raw)
	row := RefreshToken{
		ID:        id,
		UserID:    userID,
		TokenHash: hashToken(token),
		FamilyID:  familyID,
		ExpiresAt: s.now().Add(s.RefreshTTL),
	}
	if userAgent != "" {
		row.UserAgent = &userAgent
	}
	if ipHash != "" {
		row.IPHash = &ipHash
	}
	if err := s.store.CreateRefresh(ctx, row); err != nil {
		return "", err
	}
	return token, nil
}

func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func plausibleEmail(email string) bool {
	if len(email) < 3 || len(email) > 254 {
		return false
	}
	at := strings.IndexByte(email, '@')
	return at > 0 && at < len(email)-1 && !strings.ContainsAny(email, " \t\r\n")
}

func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}
