package main

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/secret"
	"github.com/Silo-Server/silo-server/internal/serversettings"
)

// TestEnvironmentSettingsShowTheSharedValueDB: API servers started with
// different values for a stored setting all show the one registration uses,
// while each keeps refusing saves of the keys its own environment sets.
// Process settings and REDIS_URL still override the stored rows.
func TestEnvironmentSettingsShowTheSharedValueDB(t *testing.T) {
	pool := multinodeTestPool(t)
	ctx := t.Context()
	const signup, password, workers = "signup.enabled", "email.smtp_password", "scanner.workers"
	keys := []string{signup, password, workers}
	rows := map[string]string{}
	found, err := pool.Query(ctx, `SELECT key, value FROM server_settings WHERE key = ANY($1)`, keys)
	if err != nil {
		t.Fatal(err)
	}
	for found.Next() {
		var key, value string
		if err := found.Scan(&key, &value); err != nil {
			t.Fatal(err)
		}
		rows[key] = value
	}
	if err := found.Err(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM server_settings WHERE key = ANY($1)`, keys)
		for key, value := range rows {
			_, _ = pool.Exec(context.Background(), `INSERT INTO server_settings (key, value) VALUES ($1, $2)`, key, value)
		}
	})

	cipher, err := secret.New([]byte("environment-settings-test-key-0123456789"))
	if err != nil {
		t.Fatal(err)
	}
	repo := serversettings.NewEncryptedSettingsRepo(serversettings.NewServerSettingsRepo(pool), cipher)
	start := func(redisURL string, vars map[string]string) *handlers.AdminHandler {
		t.Helper()
		env, err := config.ReadEnvSettings(func(name string) string { return vars[name] }, serversettings.SensitiveSettingKeys)
		if err != nil {
			t.Fatal(err)
		}
		if env, _, err = applyEnvSettings(ctx, repo, map[string]string{}, env, deploymentAIProviders{}, redisURL); err != nil {
			t.Fatal(err)
		}
		h := &handlers.AdminHandler{SettingsRepo: repo, BootstrapSensitiveConfigured: map[string]bool{}, BootstrapSensitiveValues: map[string]string{}, BootstrapEnvVars: map[string]string{}}
		addRedisBootstrapSettings(redisURL, "REDIS_URL", h.BootstrapSensitiveConfigured, h.BootstrapSensitiveValues, h.BootstrapEnvVars)
		addEnvSettingLocks(env, h.BootstrapSensitiveConfigured, h.BootstrapSensitiveValues, h.BootstrapEnvVars)
		return h
	}
	effective := func(h *handlers.AdminHandler) map[string]string {
		t.Helper()
		values, err := h.InspectAdminSettings(ctx, true)
		if err != nil {
			t.Fatal(err)
		}
		return values
	}
	users := auth.NewUserRepository(pool)
	// checkSignup compares what h shows with the registration transaction,
	// which gets as far as the unknown invite only while signup is on.
	checkSignup := func(h *handlers.AdminHandler, want string) {
		t.Helper()
		_, err := users.CreateInvited(ctx, models.CreateUserInput{}, "no-such-invite", nil)
		wantErr := auth.ErrSignupDisabled
		if want == "true" {
			wantErr = auth.ErrInviteCodeNotFound
		}
		if !errors.Is(err, wantErr) {
			t.Fatalf("registration = %v, want %v", err, wantErr)
		}
		if got := effective(h)[signup]; got != want {
			t.Fatalf("effective %s = %q, want %q as registration uses", signup, got, want)
		}
		if one, err := h.ReadAdminSetting(ctx, signup); err != nil || one.Value != want {
			t.Fatalf("single read of %s = %+v, %v; want %q", signup, one, err, want)
		}
		_, err = h.UpdateAdminSetting(ctx, signup, "true", nil)
		if apiErr, ok := errors.AsType[*handlers.APIError](err); !ok || apiErr.Status != http.StatusBadRequest || apiErr.Code != "managed_by_environment" {
			t.Fatalf("save of %s = %v, want managed_by_environment", signup, err)
		}
	}

	envA := map[string]string{"SILO_SIGNUP_ENABLED": "false", "SILO_SCANNER_WORKERS": "7", "SILO_SMTP_PASSWORD": "synthetic-password"}
	envB := map[string]string{"SILO_SIGNUP_ENABLED": "true"}
	if err := repo.Set(ctx, workers, "2"); err != nil {
		t.Fatal(err)
	}
	a := start("redis://cache.example.test:6379/3", envA)
	checkSignup(a, "false")
	before, err := a.InspectAdminSettingsSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	b := start("", envB)
	checkSignup(a, "true")
	checkSignup(b, "true")

	// A page read before B started is stale on A.
	stale := errors.New("stale")
	guard := func(now handlers.AdminSettingsSnapshot) error {
		if !maps.Equal(now.Effective, before.Effective) {
			return stale
		}
		return nil
	}
	if _, err := a.UpdateAdminSetting(ctx, "server.log_level", "debug", guard); !errors.Is(err, stale) {
		t.Fatalf("stale write on A = %v, want refused", err)
	}

	values := effective(a)
	if values[workers] != "7" || values[config.RedisDBSettingKey] != "3" {
		t.Fatalf("A shows %s %q and redis.db %q, want its own 7 and 3", workers, values[workers], values[config.RedisDBSettingKey])
	}
	if got := effective(b)[workers]; got != "2" {
		t.Fatalf("B shows %s %q, want the stored 2", workers, got)
	}

	// B's environment doesn't set the mail password, so an admin can clear it
	// there. A keeps the lock but no longer reports a password in use.
	checkPassword := func(configured bool) {
		t.Helper()
		status, err := a.InspectAdminSensitiveSettings(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if slices.Contains(status.Configured, password) != configured || status.ManagedByEnvVars[password] != "SILO_SMTP_PASSWORD" || !slices.Contains(status.Configured, "redis.url") {
			t.Fatalf("A's secret status = %+v, want %s configured %v and locked", status, password, configured)
		}
		for _, key := range []string{password, "redis.url"} {
			if _, exposed := effective(a)[key]; exposed {
				t.Fatalf("effective settings expose %s", key)
			}
		}
	}
	checkPassword(true)
	if _, err := b.UpdateAdminSetting(ctx, password, "", nil); err != nil {
		t.Fatal(err)
	}
	checkPassword(false)

	// The other order: A restarts last.
	a = start("", envA)
	checkSignup(a, "false")
	checkSignup(b, "false")
}
