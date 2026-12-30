package handlers

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/access"
	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/database/dbtest"
	"github.com/Silo-Server/silo-server/internal/mail"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

// Creating an administrator hands out access, so the Owner with two-step
// sign-in needs a recent second step for it, and an API key of the account
// cannot do it at all. A member's account needs none.
func TestCreateAdministratorNeedsAFreshSecondFactorDB(t *testing.T) {
	// Its own database: it moves the server's ownership.
	pool, err := pgxpool.New(t.Context(), dbtest.Own(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(t.Context(), sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	users := auth.NewUserRepository(pool)
	suffix := uuid.NewString()[:12]
	owner, err := users.Create(t.Context(), models.CreateUserInput{Username: "creator-" + suffix, Email: "creator-" + suffix + "@example.test", Password: "correct horse battery", Role: models.RoleAdmin})
	if err != nil {
		t.Fatal(err)
	}
	exec(`UPDATE users SET is_owner = true WHERE id = $1`, owner.ID)
	exec(`INSERT INTO auth_second_factor_accounts (user_id, enrolled) VALUES ($1, true)`, owner.ID)
	session := uuid.NewString()
	exec(`INSERT INTO auth_sessions (id, user_id, opened_via, sign_in_evidence, second_factor_at, expires_at)
		VALUES ($1, $2, 'password', 'password_second_factor', now() - interval '10 minutes', now() + interval '1 hour')`, session, owner.ID)

	h := NewAdminHandler(users, pool, pgstore.NewPostgresProvider(pool))
	h.AccessGroups = access.NewGroupStore(pool)
	create := func(claims *auth.Claims, name, role string) error {
		_, err := h.CreateAdminAccount(apimw.SetClaims(t.Context(), claims), auth.CreateAccountInput{
			User: models.CreateUserInput{Username: name + "-" + suffix, Email: name + "-" + suffix + "@example.test", Password: "correct horse battery", Role: role}})
		return err
	}
	signedIn := &auth.Claims{UserID: owner.ID, Role: models.RoleAdmin, SessionID: session, TokenType: auth.TokenTypeAccess}
	if _, stale := errors.AsType[*auth.FreshSecondFactorRequiredError](create(signedIn, "stale", models.RoleAdmin)); !stale {
		t.Error("ten minutes after the step an administrator was created")
	}
	if err := create(&auth.Claims{UserID: owner.ID, Role: models.RoleAdmin, TokenType: auth.TokenTypeAPIKey}, "key", models.RoleAdmin); !errors.Is(err, auth.ErrSecondFactorSessionRequired) {
		t.Errorf("an API key: %v, want a refusal", err)
	}
	if err := create(signedIn, "member", models.RoleUser); err != nil {
		t.Errorf("a member's account: %v", err)
	}
	var made int
	if err := pool.QueryRow(t.Context(), `SELECT count(*) FROM users WHERE username LIKE '%' || $1`, suffix).Scan(&made); err != nil || made != 2 {
		t.Errorf("%d accounts, %v; want the Owner and the member", made, err)
	}
	exec(`UPDATE auth_sessions SET second_factor_at = now() - interval '9 minutes' WHERE id = $1`, session)
	if err := create(signedIn, "fresh", models.RoleAdmin); err != nil {
		t.Errorf("a recent step: %v", err)
	}
}

// An app from before two-step sign-in shows this text as it is, so it says
// where the device can still be approved.
func TestDeviceApprovalNamesTheWebBrowser(t *testing.T) {
	apiErr, ok := errors.AsType[*APIError](deviceDecisionError(&auth.FreshSecondFactorRequiredError{}))
	if !ok || apiErr.Status != http.StatusForbidden || !strings.Contains(apiErr.Message, "website in your browser") {
		t.Fatalf("refusal = %+v", apiErr)
	}
}

// The email cannot know how the account signs in: a directory or a provider
// may, with no password at all.
func TestSecondFactorResetEmailPromisesNoPassword(t *testing.T) {
	message := secondFactorResetEmail(mail.Brand{}, "Silo", &models.User{Username: "alice", Email: "alice@example.test"})
	for _, body := range []string{message.TextBody, message.HTMLBody} {
		if strings.Contains(body, "Sign in with your password") || !strings.Contains(body, "Sign in the way you usually do") {
			t.Errorf("the email says %q", body)
		}
	}
}
