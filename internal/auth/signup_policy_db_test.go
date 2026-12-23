package auth

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/serversettings"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

func TestSignupPolicySerializationDB(t *testing.T) {
	env := newExternalSignInEnv(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	t.Cleanup(saveSettings(t, env.pool, "signup.enabled"))
	env.setSetting(t, config.AuthLocalPasswordLoginSettingKey, "true")
	creator := env.localAccount(t, "signup-policy-owner", models.RoleAdmin)
	peerConfig := env.pool.Config()
	peerConfig.ConnConfig.RuntimeParams["application_name"] = env.name("signup-policy-peer")
	peer, err := pgxpool.NewWithConfig(ctx, peerConfig)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(peer.Close)
	node := func(pool *pgxpool.Pool) *Service {
		users, sessions := NewUserRepository(pool), NewSessionRepository(pool)
		return NewService(NewLocalProvider(users, sessions), NewJWTService("synthetic-signup-policy-secret", time.Minute, time.Hour), sessions, users, NewInviteCodeRepository(pool), serversettings.NewServerSettingsRepo(pool), pgstore.NewPostgresProvider(pool))
	}
	a, b := node(env.pool), node(peer)
	settings := serversettings.NewServerSettingsRepo(peer)
	setEnabled := func(t *testing.T, enabled string) {
		t.Helper()
		if err := settings.Set(ctx, "signup.enabled", enabled); err != nil {
			t.Fatal(err)
		}
	}
	invite := func(t *testing.T, label string) string {
		t.Helper()
		code := env.name(label)
		if _, err := env.pool.Exec(ctx, `INSERT INTO invite_codes (code,max_uses,created_by) VALUES ($1,1,$2)`, code, creator.ID); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
			defer cancel()
			_, _ = env.pool.Exec(cleanupCtx, `DELETE FROM invite_codes WHERE code=$1`, code)
		})
		return code
	}
	signup := func(svc *Service, name, code string) error {
		_, _, err := svc.Signup(ctx, name, name+"@example.test", "correct horse battery", code, true, "Home", "test", "")
		return err
	}

	t.Run("a spent invite and a disabled signup are refused", func(t *testing.T) {
		setEnabled(t, "true")
		code, name := invite(t, "signup-first"), env.name("committed-signup")
		if err := signup(a, name, code); err != nil {
			t.Fatalf("signup while enabled = %v", err)
		}
		setEnabled(t, "false")
		checkSignupPolicyCounts(t, ctx, env.pool, name, code, 1)
		if err := signup(b, name, code); !errors.Is(err, ErrSignupDisabled) {
			t.Fatalf("retry after disable = %v, want ErrSignupDisabled", err)
		}
		setEnabled(t, "true")
		if err := signup(b, env.name("second-signup"), code); !errors.Is(err, ErrInviteCodeExhausted) {
			t.Fatalf("spent invite on peer = %v, want ErrInviteCodeExhausted", err)
		}
		checkSignupPolicyCounts(t, ctx, env.pool, name, code, 1)
		if _, err := b.users.GetByUsername(ctx, env.name("second-signup")); !IsNotFound(err) {
			t.Fatalf("exhausted invite created a second account: %v", err)
		}
	})
}

func checkSignupPolicyCounts(t *testing.T, ctx context.Context, pool *pgxpool.Pool, name, code string, want int) {
	t.Helper()
	var accounts, profiles, uses int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM users WHERE username=$1`, name).Scan(&accounts); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM user_profiles p JOIN users u ON u.id=p.user_id WHERE u.username=$1`, name).Scan(&profiles); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT use_count FROM invite_codes WHERE code=$1`, code).Scan(&uses); err != nil {
		t.Fatal(err)
	}
	t.Logf("accounts=%d profiles=%d invite uses=%d, want each %d", accounts, profiles, uses, want)
	if accounts != want || profiles != want || uses != want {
		t.Fatalf("accounts=%d profiles=%d invite uses=%d, want each %d", accounts, profiles, uses, want)
	}
}
