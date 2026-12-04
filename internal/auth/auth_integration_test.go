//go:build integration

package auth_test

import (
	"context"
	stderrors "errors"
	"path/filepath"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	authmigrations "github.com/donaina/echo/db/auth"
	"github.com/donaina/echo/internal/auth"
	"github.com/donaina/echo/internal/platform/keys"
	"github.com/donaina/echo/internal/platform/migrate"
	"github.com/donaina/echo/internal/platform/postgres"
	"github.com/donaina/echo/internal/platform/testkit"
)

func setup(t *testing.T) (*auth.Service, *auth.Keyset, *pgxpool.Pool) {
	t.Helper()
	ctx := context.Background()
	pool, err := postgres.NewPool(ctx, testkit.Postgres(t), 4)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(pool.Close)
	if err := migrate.Up(ctx, pool, authmigrations.Migrations); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	dir := t.TempDir()
	keyPath := filepath.Join(dir, "auth.pem")
	if _, err := keys.Generate(keyPath); err != nil {
		t.Fatalf("generate key: %v", err)
	}
	keyset, err := auth.LoadKeyset(keyPath, dir)
	if err != nil {
		t.Fatalf("keyset: %v", err)
	}

	opts, err := redis.ParseURL(testkit.Redis(t))
	if err != nil {
		t.Fatalf("redis url: %v", err)
	}
	rdb := redis.NewClient(opts)
	t.Cleanup(func() { _ = rdb.Close() })

	svc := auth.NewService(auth.NewStore(pool), keyset, auth.NewDenylist(rdb))
	return svc, keyset, pool
}

func TestRegisterLoginAndTokenClaims(t *testing.T) {
	svc, keyset, _ := setup(t)
	ctx := context.Background()

	user, err := svc.Register(ctx, "Alice@Example.com ", "correct horse battery staple")
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	if user.EmailNormalised != "alice@example.com" || user.Role != auth.RoleCustomer {
		t.Fatalf("user = %+v", user)
	}

	if _, err := svc.Register(ctx, "alice@example.com", "another long password"); !stderrors.Is(err, auth.ErrEmailTaken) {
		t.Fatalf("duplicate registration = %v, want ErrEmailTaken", err)
	}
	if _, err := svc.Register(ctx, "bob@example.com", "short"); err == nil {
		t.Fatal("registered with an 5-character password")
	}

	session, err := svc.Login(ctx, "ALICE@example.com", "correct horse battery staple", "test-agent", "iphash")
	if err != nil {
		t.Fatalf("Login: %v", err)
	}
	if session.AccessToken == "" || session.Refresh == "" || session.SessionID == "" {
		t.Fatalf("session is incomplete: %+v", session)
	}

	claims, err := keyset.Verify(session.AccessToken)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if claims.Subject != user.ID || claims.SessionID != session.SessionID {
		t.Fatalf("claims = %+v", claims)
	}
	if len(claims.Scope) != 1 || claims.Scope[0] != "transfer:create" {
		t.Fatalf("customer scopes = %v, want transfer:create only", claims.Scope)
	}
}

func TestLoginRefusesBadCredentialsIdentically(t *testing.T) {
	svc, _, _ := setup(t)
	ctx := context.Background()
	if _, err := svc.Register(ctx, "alice@example.com", "correct horse battery staple"); err != nil {
		t.Fatalf("Register: %v", err)
	}

	_, wrongPassword := svc.Login(ctx, "alice@example.com", "wrong password here", "", "")
	_, unknownUser := svc.Login(ctx, "nobody@example.com", "wrong password here", "", "")
	if !stderrors.Is(wrongPassword, auth.ErrInvalidCredentials) {
		t.Fatalf("wrong password = %v", wrongPassword)
	}
	if !stderrors.Is(unknownUser, auth.ErrInvalidCredentials) {
		t.Fatalf("unknown user = %v", unknownUser)
	}
}

func TestRefreshRotatesAndDetectsReuse(t *testing.T) {
	svc, _, _ := setup(t)
	ctx := context.Background()
	if _, err := svc.Register(ctx, "alice@example.com", "correct horse battery staple"); err != nil {
		t.Fatalf("Register: %v", err)
	}
	session, err := svc.Login(ctx, "alice@example.com", "correct horse battery staple", "", "")
	if err != nil {
		t.Fatalf("Login: %v", err)
	}

	rotated, err := svc.Refresh(ctx, session.Refresh, "", "")
	if err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	if rotated.Refresh == session.Refresh {
		t.Fatal("refresh did not rotate the token")
	}
	if rotated.SessionID != session.SessionID {
		t.Fatal("rotation changed the session")
	}

	// The rotated-away token is now a theft signal: its reuse kills the family.
	if _, err := svc.Refresh(ctx, session.Refresh, "", ""); !stderrors.Is(err, auth.ErrInvalidCredentials) {
		t.Fatalf("reuse = %v, want invalid credentials", err)
	}
	// The new token is dead too, because the family was revoked.
	if _, err := svc.Refresh(ctx, rotated.Refresh, "", ""); !stderrors.Is(err, auth.ErrInvalidCredentials) {
		t.Fatalf("token in a revoked family = %v, want invalid credentials", err)
	}
}

func TestLogoutRevokesTheSession(t *testing.T) {
	svc, _, _ := setup(t)
	ctx := context.Background()
	if _, err := svc.Register(ctx, "alice@example.com", "correct horse battery staple"); err != nil {
		t.Fatalf("Register: %v", err)
	}
	session, err := svc.Login(ctx, "alice@example.com", "correct horse battery staple", "", "")
	if err != nil {
		t.Fatalf("Login: %v", err)
	}

	live, err := svc.Introspect(ctx, session.AccessToken)
	if err != nil || !live.Active {
		t.Fatalf("introspect before logout = %+v, %v", live, err)
	}

	if err := svc.Logout(ctx, session.AccessToken); err != nil {
		t.Fatalf("Logout: %v", err)
	}
	dead, err := svc.Introspect(ctx, session.AccessToken)
	if err != nil || dead.Active {
		t.Fatalf("introspect after logout = %+v, %v", dead, err)
	}
	if _, err := svc.Refresh(ctx, session.Refresh, "", ""); !stderrors.Is(err, auth.ErrInvalidCredentials) {
		t.Fatalf("refresh after logout = %v", err)
	}
}

func TestLockoutAfterRepeatedFailures(t *testing.T) {
	svc, _, _ := setup(t)
	ctx := context.Background()
	if _, err := svc.Register(ctx, "alice@example.com", "correct horse battery staple"); err != nil {
		t.Fatalf("Register: %v", err)
	}
	for i := 0; i < svc.MaxFailures; i++ {
		if _, err := svc.Login(ctx, "alice@example.com", "wrong password here", "", ""); !stderrors.Is(err, auth.ErrInvalidCredentials) {
			t.Fatalf("attempt %d = %v", i, err)
		}
	}
	// Even the right password is refused while the lock holds.
	if _, err := svc.Login(ctx, "alice@example.com", "correct horse battery staple", "", ""); !stderrors.Is(err, auth.ErrInvalidCredentials) {
		t.Fatalf("login while locked = %v", err)
	}
}

func TestOperatorCarriesTheOperatorScopes(t *testing.T) {
	svc, _, _ := setup(t)
	ctx := context.Background()
	user, err := svc.CreateOperator(ctx, "ops@echo.local", "operator password one")
	if err != nil {
		t.Fatalf("CreateOperator: %v", err)
	}
	if user.Role != auth.RoleOperator {
		t.Fatalf("role = %q", user.Role)
	}
	session, err := svc.Login(ctx, "ops@echo.local", "operator password one", "", "")
	if err != nil {
		t.Fatalf("Login: %v", err)
	}
	claimsScopes := auth.Scopes(auth.RoleOperator)
	found := 0
	for _, want := range []string{"wallet:read", "wallet:write", "transfer:read"} {
		for _, got := range claimsScopes {
			if got == want {
				found++
			}
		}
	}
	if found != 3 {
		t.Fatalf("operator scopes = %v", claimsScopes)
	}
	_ = session
}
