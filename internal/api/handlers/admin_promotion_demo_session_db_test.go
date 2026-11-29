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

// TestAdminPromotionKeepsDemoSessionDB records what an administrator's
// promotion of the demo account does to a demo session on this branch
// today, for a ruling: UpdateAdminAccount, the path an administrator's
// promotion takes, revokes the account's keys and the sessions they opened,
// API keys and links, and leaves every other session, so a demo session
// survives and its next refresh carries the administrator role. Its kind
// still refuses what creates lasting access.
//
// The change that signs an account out everywhere when an administrator
// promotes it revokes every session in this same call. Once it is merged
// here the refresh below is refused and this test fails: invert it then, to
// assert the demo session ends at promotion.
func TestAdminPromotionKeepsDemoSessionDB(t *testing.T) {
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

	pair, err := svc.Refresh(ctx, refresh)
	if err != nil {
		t.Fatalf("a demo session outlived promotion until promotion signed the account out everywhere; "+
			"if that change is now merged, invert this test. refresh: %v", err)
	}
	claims, err := jwt.ValidateToken(pair.AccessToken)
	if err != nil {
		t.Fatal(err)
	}
	if claims.Role != models.RoleAdmin {
		t.Fatalf("refreshed role = %q, want admin", claims.Role)
	}
	if err := auth.SessionAllows(ctx, pool, claims, auth.ActionManageKeys); !errors.Is(err, auth.ErrSessionNotAllowed) {
		t.Fatalf("promoted demo session, manage keys: %v, want ErrSessionNotAllowed", err)
	}
}
