package auth_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/audiobooks"
	"github.com/Silo-Server/silo-server/internal/audiobooks/abs"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

type absConfig struct{}

func (absConfig) JWTSecret(context.Context) ([]byte, error) {
	return []byte("abs-two-step-test-secret-0123456789"), nil
}
func (absConfig) AccessTTL(context.Context) (time.Duration, error)     { return 0, nil }
func (absConfig) RefreshTTL(context.Context) (time.Duration, error)    { return 0, nil }
func (absConfig) StandaloneLoginEnabled(context.Context) (bool, error) { return true, nil }

// An Audiobookshelf app that signed in before the account turned two-step
// sign-in on cannot refresh its way past it: neither with the refresh token
// it holds, nor with the one it just exchanged, which otherwise still works
// for a short grace period.
func TestEnrollmentEndsAudiobookshelfRefreshDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	pool, err := pgxpool.New(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	const password = "correct horse battery"
	users, sessions := auth.NewUserRepository(pool), auth.NewSessionRepository(pool)
	name := "abstwostep-" + uuid.NewString()[:12]
	user, err := users.Create(t.Context(), models.CreateUserInput{Username: name, Email: name + "@example.test", Password: password, Role: models.RoleUser})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, user.ID) })
	svc := auth.NewService(auth.NewLocalProvider(users, sessions), auth.NewJWTService("abs-two-step-test-jwt-secret-0123456789", time.Minute, time.Hour),
		sessions, users, nil, nil, nil)
	limiter := abs.NewLoginLimiter()
	t.Cleanup(limiter.Stop)
	router := chi.NewRouter()
	abs.New(abs.Dependencies{
		MediaStore:    &audiobooks.ABSMediaStore{},
		TokenStore:    &audiobooks.ABSSessionStore{Pool: pool},
		CredValidator: &audiobooks.SiloCredValidator{Auth: svc, Pool: pool, Stores: pgstore.NewPostgresProvider(pool)},
		Config:        absConfig{},
		LoginLimiter:  limiter,
	}).Mount(router)

	// send answers the status and the refresh token in the reply.
	send := func(path, header, value, body string) (int, string) {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(header, value)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		var reply struct {
			User struct {
				RefreshToken string `json:"refreshToken"`
			} `json:"user"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &reply)
		return rec.Code, reply.User.RefreshToken
	}
	refresh := func(token string) (int, string) { return send("/auth/refresh", "x-refresh-token", token, "") }

	status, exchanged := send("/login", "x-return-tokens", "true", fmt.Sprintf(`{"username":%q,"password":%q}`, name, password))
	if status != http.StatusOK || exchanged == "" {
		t.Fatalf("sign-in = %d, want 200 with a refresh token", status)
	}
	status, held := refresh(exchanged)
	if status != http.StatusOK || held == "" {
		t.Fatalf("refresh before = %d, want 200 with a refresh token", status)
	}
	if status, _ := refresh(exchanged); status != http.StatusOK {
		t.Fatalf("refresh with the exchanged token before = %d, want 200", status)
	}

	auth.EnrollForTest(t, svc, user, password)

	for label, token := range map[string]string{"held": held, "exchanged": exchanged} {
		if status, again := refresh(token); status != http.StatusUnauthorized || again != "" {
			t.Errorf("refresh with the %s token after = %d, want 401 and no token", label, status)
		}
	}
}
