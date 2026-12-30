package invitations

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

// An invitation to be an administrator hands out as much as creating one, so
// an inviter with two-step sign-in needs a recent second step to send it and
// to send it again. Any other invitation needs none.
func TestAdminInvitationNeedsAFreshSecondFactorDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	pool, err := pgxpool.New(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	name := "inviter-" + uuid.NewString()[:12]
	inviter, err := auth.NewUserRepository(pool).Create(t.Context(), models.CreateUserInput{Username: name, Email: name + "@example.test", Password: "correct horse battery", Role: models.RoleAdmin})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM invitations WHERE invited_by = $1`, inviter.ID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, inviter.ID)
	})
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(t.Context(), sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	repo := NewRepository(pool)
	input := func(role string) models.CreateInvitationInput {
		return models.CreateInvitationInput{Role: role, Delivery: models.InvitationDeliveryLink, InvitedBy: int64(inviter.ID), ExpiresAt: time.Now().Add(time.Hour)}
	}
	create := func(ctx context.Context, role string) (*models.Invitation, error) {
		return repo.Create(ctx, input(role), HashToken(uuid.NewString()))
	}
	resend := func(ctx context.Context, id int64) error {
		// What the caller says about the role does not count: the stored one does.
		_, err := repo.Resend(ctx, id, input(models.RoleUser), HashToken(uuid.NewString()))
		return err
	}
	sent, err := create(t.Context(), models.RoleAdmin)
	if err != nil {
		t.Fatalf("an inviter without two-step sign-in: %v", err)
	}

	exec(`INSERT INTO auth_second_factor_accounts (user_id, enrolled) VALUES ($1, true)`, inviter.ID)
	session := uuid.NewString()
	exec(`INSERT INTO auth_sessions (id, user_id, opened_via, sign_in_evidence, second_factor_at, expires_at)
		VALUES ($1, $2, 'password', 'password_second_factor', now() - interval '10 minutes', now() + interval '1 hour')`, session, inviter.ID)
	ctx := auth.WithClaims(t.Context(), &auth.Claims{UserID: inviter.ID, SessionID: session, TokenType: auth.TokenTypeAccess})
	key := auth.WithClaims(t.Context(), &auth.Claims{UserID: inviter.ID, TokenType: auth.TokenTypeAPIKey})

	_, createErr := create(ctx, models.RoleAdmin)
	for action, err := range map[string]error{"create": createErr, "resend": resend(ctx, sent.ID)} {
		if _, stale := errors.AsType[*auth.FreshSecondFactorRequiredError](err); !stale {
			t.Errorf("%s ten minutes after the step: %v, want a refusal", action, err)
		}
	}
	if _, err := create(key, models.RoleAdmin); !errors.Is(err, auth.ErrSecondFactorSessionRequired) {
		t.Errorf("an API key: %v, want a refusal", err)
	}
	if _, err := create(ctx, models.RoleUser); err != nil {
		t.Errorf("inviting a member: %v", err)
	}
	var admins int
	if err := pool.QueryRow(t.Context(), `SELECT count(*) FROM invitations WHERE invited_by = $1 AND role = 'admin' AND revoked_at IS NULL`, inviter.ID).Scan(&admins); err != nil || admins != 1 {
		t.Errorf("%d open administrator invitations after the refusals, %v; want the first one untouched", admins, err)
	}

	exec(`UPDATE auth_sessions SET second_factor_at = now() - interval '9 minutes' WHERE id = $1`, session)
	if _, err := create(ctx, models.RoleAdmin); err != nil {
		t.Errorf("create with a recent step: %v", err)
	}
	if err := resend(ctx, sent.ID); err != nil {
		t.Errorf("resend with a recent step: %v", err)
	}
}
