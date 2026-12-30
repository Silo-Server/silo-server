package passwordreset

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/models"
)

// A reset link changes the password of an account with two-step sign-in and
// opens no session, so whoever reads the person's mail does not get in. An
// administrator with two-step sign-in makes no link without a fresh second
// step. Accounts without it are signed in and served as before.
func TestResetLinkOfTwoStepAccountDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	users, sessions := auth.NewUserRepository(pool), auth.NewSessionRepository(pool)
	signIn := auth.NewService(auth.NewLocalProvider(users, sessions), auth.NewJWTService("reset-test-secret-reset-test-secret", time.Minute, time.Hour), sessions, users, nil, nil, nil)
	repo := NewRepository(pool)
	service := &Service{repo: repo, users: users, sessions: signIn, mail: &fakeMail{}, settings: fakeSettings{}, ttl: DefaultTTL, now: time.Now}
	account := func(t *testing.T, role string, enrolled bool) *models.User {
		name := "two-step-reset-" + uuid.NewString()[:8]
		user, err := users.Create(ctx, models.CreateUserInput{Username: name, Email: name + "@example.test", Password: "old password old", Role: role})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = users.Delete(context.WithoutCancel(ctx), user.ID) })
		if enrolled {
			if _, err := pool.Exec(ctx, `INSERT INTO auth_second_factor_accounts (user_id, enrolled) VALUES ($1, true)`, user.ID); err != nil {
				t.Fatal(err)
			}
		}
		return user
	}
	issue := func(user *models.User, issuer Issuer) (string, error) {
		token := uuid.NewString()
		return token, repo.Issue(ctx, user.ID, user.Email, auth.HashLinkToken(token), issuer, time.Now().Add(time.Hour), DeliveryLink)
	}
	for _, enrolled := range []bool{false, true} {
		t.Run(map[bool]string{false: "not enrolled", true: "enrolled"}[enrolled], func(t *testing.T) {
			user := account(t, models.RoleUser, enrolled)
			token, err := issue(user, Issuer{})
			if err != nil {
				t.Fatal(err)
			}
			pair, got, err := service.Complete(ctx, token, "new password new", "thief", "")
			if got == nil || got.ID != user.ID || (pair == nil) != enrolled || errors.Is(err, ErrSessionStart) != enrolled {
				t.Fatalf("complete = %+v, %+v, %v", pair, got, err)
			}
			var live int
			if err := pool.QueryRow(ctx, `SELECT count(*) FROM auth_sessions WHERE user_id = $1 AND revoked_at IS NULL`, user.ID).Scan(&live); err != nil || (live == 0) != enrolled {
				t.Fatalf("%d sessions, %v", live, err)
			}
			// The password did change.
			_, _, err = signIn.LoginWithSecondFactor(ctx, "", user.Username, "new password new", "app", "")
			if errors.Is(err, auth.ErrSecondFactorRequired) != enrolled || errors.Is(err, auth.ErrInvalidCredentials) {
				t.Fatalf("the new password = %v", err)
			}

			_, err = issue(user, Issuer{ID: account(t, models.RoleAdmin, enrolled).ID})
			if auth.NeedsSecondFactor(err) != enrolled || (err == nil) == enrolled {
				t.Fatalf("an administrator's link = %v", err)
			}
		})
	}
}
