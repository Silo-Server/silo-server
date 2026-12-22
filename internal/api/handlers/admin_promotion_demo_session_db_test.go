package handlers

import (
	"context"
	"errors"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

// TestAdminPromotionEndsDemoSessionDB shows that an administrator's promotion
// of the demo account ends a demo session: UpdateAdminAccount, the path an
// administrator's promotion takes, revokes every session of the account, so
// a demo session's next refresh is refused and never carries the
// administrator role.
func TestAdminPromotionEndsDemoSessionDB(t *testing.T) {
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
	suffix := strconv.FormatInt(time.Now().UnixNano(), 10)
	insert := func(label, role string, owner bool) int {
		t.Helper()
		var id int
		if err := pool.QueryRow(ctx, `INSERT INTO users (username, email, password_hash, role, enabled, is_owner)
			VALUES ($1, $2, 'x', $3, true, $4) RETURNING id`, label+"-"+suffix, label+"-"+suffix+"@example.invalid", role, owner).Scan(&id); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			cleanup := context.Background()
			_, _ = pool.Exec(cleanup, `DELETE FROM auth_sessions WHERE user_id = $1`, id)
			_, _ = pool.Exec(cleanup, `DELETE FROM users WHERE id = $1`, id)
		})
		return id
	}
	var ownerID int
	if err := pool.QueryRow(ctx, `SELECT id FROM users WHERE is_owner`).Scan(&ownerID); err != nil {
		ownerID = insert("promote-owner", models.RoleAdmin, true)
	}
	visitorID := insert("promote-demo-visitor", models.RoleUser, false)

	users := auth.NewUserRepository(pool)
	sessions := auth.NewSessionRepository(pool)
	jwt := auth.NewJWTService("demo-promotion-test-jwt-secret", time.Hour, 30*24*time.Hour)
	svc := auth.NewService(nil, jwt, sessions, users, nil, nil, pgstore.NewPostgresProvider(pool))
	demo := models.AuthSession{ID: uuid.NewString(), UserID: visitorID, DeviceName: "demo-" + suffix,
		ExpiresAt: time.Now().Add(24 * time.Hour), OpenedVia: models.SessionOpenedDemo}
	if err := sessions.Create(ctx, demo); err != nil {
		t.Fatal(err)
	}
	refresh, err := jwt.GenerateRefreshToken(visitorID, models.RoleUser, demo.ID)
	if err != nil {
		t.Fatal(err)
	}

	h := NewAdminHandler(users, pool, nil)
	ownerCtx := apimw.SetClaims(ctx, &auth.Claims{UserID: ownerID, Role: models.RoleAdmin, TokenType: auth.TokenTypeAccess})
	if _, err := h.UpdateAdminAccount(ownerCtx, visitorID, -1, 0, models.UpdateUserInput{Role: new(models.RoleAdmin)}); err != nil {
		t.Fatalf("promote: %v", err)
	}

	if _, err := svc.Refresh(ctx, refresh); !errors.Is(err, auth.ErrSessionRevoked) {
		t.Fatalf("refresh of a demo session after promotion: %v, want ErrSessionRevoked", err)
	}
	var revoked bool
	if err := pool.QueryRow(ctx, `SELECT revoked_at IS NOT NULL FROM auth_sessions WHERE id = $1`, demo.ID).Scan(&revoked); err != nil {
		t.Fatal(err)
	}
	if !revoked {
		t.Fatal("promotion left the demo session live")
	}
}
