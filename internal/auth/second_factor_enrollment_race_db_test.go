package auth

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/models"
)

// blockedBy waits until a backend waits for a lock pid holds, and answers
// that backend.
func blockedBy(t *testing.T, pool *pgxpool.Pool, pid uint32) uint32 {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); {
		var waiting *uint32
		if err := pool.QueryRow(t.Context(), `SELECT min(pid)::bigint FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid))`, int32(pid)).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting != nil {
			return *waiting
		}
		time.Sleep(5 * time.Millisecond) //nolint:forbidigo // polls the locks, the observable state
	}
	t.Fatal("nothing waited for the lock")
	return 0
}

// whileEnrolling runs action so that it waits for the account an enrollment
// holds, lets the enrollment commit, and answers what action answered. The
// enrollment is held by a lock on its own pending setup, which it reaches
// after the account.
func (e *secondFactorEnv) whileEnrolling(t *testing.T, user *models.User, action func() error) error {
	t.Helper()
	claims := e.session(t, user)
	setup, err := e.factors.BeginTOTP(t.Context(), SecondFactorChange{Claims: claims, Password: localTestPassword})
	if err != nil {
		t.Fatal(err)
	}
	holder, err := e.pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Rollback(context.WithoutCancel(t.Context())) }()
	if _, err := holder.Exec(t.Context(), `SELECT 1 FROM auth_second_factors WHERE id = $1 FOR UPDATE`, setup.ID); err != nil {
		t.Fatal(err)
	}
	enrolled, acted := make(chan error, 1), make(chan error, 1)
	code := authenticator{env: e, secret: setup.Secret}.code(t, 0)
	go func() {
		_, err := e.factors.ConfirmTOTP(t.Context(), claims, ActingProfile{}, TOTPConfirmation{EnrollmentID: setup.ID, Code: code})
		enrolled <- err
	}()
	enrolling := blockedBy(t, e.pool, holder.Conn().PgConn().PID())
	go func() { acted <- action() }()
	blockedBy(t, e.pool, enrolling)
	if err := holder.Rollback(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := <-enrolled; err != nil {
		t.Fatalf("enrollment: %v", err)
	}
	return <-acted
}

// A provider sign-in whose email matches an account that turns two-step
// sign-in on at the same moment goes on as if it had never matched: the
// account keeps its password and session and gets no identity.
func TestEmailAutoMatchWaitsForEnrollmentDB(t *testing.T) {
	env := newSecondFactorEnv(t)
	env.setSetting(t, config.AuthEmailAutoMatchSettingKey, "true")
	verified := true
	for _, tc := range []struct {
		name      string
		provision bool
		want      error
	}{
		{"creating", true, ErrEmailInUse},
		{"not-creating", false, ErrAccountRequired},
	} {
		t.Run(tc.name, func(t *testing.T) {
			user := env.localAccount(t, "match-"+tc.name, models.RoleUser)
			identity := env.identity("idp-" + tc.name)
			identity.Email, identity.EmailVerified = user.Email, &verified
			err := env.whileEnrolling(t, user, func() error {
				_, err := env.resolve(t, identity, tc.provision, 0)
				return err
			})
			if !errors.Is(err, tc.want) {
				t.Errorf("sign-in = %v, want %v", err, tc.want)
			}
			if _, err := identityBySubject(t.Context(), env.pool, env.installationID, identity.Subject); !errors.Is(err, ErrIdentityNotFound) {
				t.Errorf("identity after the sign-in: %v, want none", err)
			}
			after, err := NewUserRepository(env.pool).GetByID(t.Context(), user.ID)
			if err != nil || !after.LocalPasswordLoginEnabled {
				t.Errorf("the account lost its password sign-in (%v)", err)
			}
			if n := env.activeSessions(t, user.ID); n != 1 {
				t.Errorf("%d sessions left, want the one that enrolled", n)
			}
		})
	}
}

// An API key asked for by a session that an enrollment ends is not made
// after it: the request waits for the account and is judged as it is then.
func TestCreateAPIKeyWaitsForEnrollmentDB(t *testing.T) {
	env := newSecondFactorEnv(t)
	user := env.localAccount(t, "key", models.RoleUser)
	ctx := WithClaims(t.Context(), env.session(t, user))
	keys := NewAPIKeyRepository(env.pool)
	err := env.whileEnrolling(t, user, func() error {
		_, err := keys.Create(ctx, user.ID, "late", nil)
		return err
	})
	wantErr(t, err, ErrSessionRevoked)
}
