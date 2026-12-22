package auth

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/models"
)

// singleConnectionService is env's service on a pool of one connection, so a
// revocation that asks the pool for a second connection while it holds the
// first waits until ctx ends.
func singleConnectionService(t *testing.T, env *keyEnv) *Service {
	t.Helper()
	config := env.pool.Config()
	config.MaxConns = 1
	config.MinConns = 0
	pool, err := pgxpool.NewWithConfig(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	users, sessions := NewUserRepository(pool), NewSessionRepository(pool)
	return NewService(NewLocalProvider(users, sessions), env.jwt, sessions, users, nil, nil, nil)
}

// A session limited to itself that tries to end another session is refused
// without a second connection: the refusal is worked out before the
// revocation's transaction holds the pool's only one.
func TestLimitedSessionRefusalNeedsOneConnectionDB(t *testing.T) {
	env := newSetupCodeEnv(t, "revokepool")
	user := env.localAccount(t, "revokepool-alex", models.RoleUser)
	issued := env.issueSetupCode(t, env.loginSession(t, user, models.SessionOpenedPassword, nil))
	pair, err := env.signInWithCode(t, issued.Code)
	if err != nil {
		t.Fatal(err)
	}
	other := env.loginSession(t, user, models.SessionOpenedPassword, nil)
	svc := singleConnectionService(t, env)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	err = svc.RevokeSessionChecked(ctx, pair.SessionID, other.SessionID, user.ID, nil)
	if !errors.Is(err, ErrSetupCodeSessionOutOfReach) {
		t.Fatalf("ending another session on a pool of one: %v, want ErrSetupCodeSessionOutOfReach", err)
	}
}
