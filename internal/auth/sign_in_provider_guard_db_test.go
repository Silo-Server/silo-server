package auth

import (
	"context"
	"errors"
	"testing"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/plugins"
)

// signInGuardEnv is one provider people can sign in with (an OpenID
// Connect binding with a public URL set), with no other enabled OIDC or
// LDAP binding in the database.
type signInGuardEnv struct {
	*externalSignInEnv
	oidc     int
	bindings *plugins.RuntimeConfigStore
	installs *plugins.InstallationStore
}

func newSignInGuardEnv(t *testing.T) *signInGuardEnv {
	t.Helper()
	env := newExternalSignInEnv(t)
	t.Cleanup(saveSettings(t, env.pool, config.ServerPublicURLSettingKey))
	var others int
	if err := env.pool.QueryRow(t.Context(), `SELECT COUNT(*) FROM plugin_auth_bindings b
		JOIN plugin_installations p ON p.id = b.plugin_installation_id AND p.enabled
		WHERE `+primarySignInBindingSQL("b")).Scan(&others); err != nil {
		t.Fatal(err)
	}
	if others > 0 {
		t.Skipf("%d enabled sign-in bindings already in the database", others)
	}
	env.setSetting(t, config.ServerPublicURLSettingKey, "https://silo.example.test")
	return &signInGuardEnv{
		externalSignInEnv: env,
		oidc:              env.authInstallation(t, "guard-oidc", "oidc", "oauth2", true),
		bindings:          plugins.NewRuntimeConfigStore(env.pool, nil),
		installs:          plugins.NewInstallationStore(env.pool),
	}
}

// TestSignInProviderGuardDB pins the reverse door: while password sign-in is
// off, no write may take away the last provider people can sign in with,
// since only break-glass admins could sign in after it. Each write is
// allowed with passwords on, or while another provider remains.
func TestSignInProviderGuardDB(t *testing.T) {
	writes := []struct {
		name  string
		apply func(e *signInGuardEnv) error
	}{
		{"disable the binding", func(e *signInGuardEnv) error {
			return e.bindings.UpsertAuthBinding(context.Background(), plugins.AuthBinding{InstallationID: e.oidc, CapabilityID: "oidc", Enabled: false})
		}},
		{"disable the installation", func(e *signInGuardEnv) error {
			return e.installs.Update(context.Background(), e.oidc, plugins.UpdateInstallationInput{Enabled: new(false)})
		}},
		{"uninstall", func(e *signInGuardEnv) error {
			return e.installs.Delete(context.Background(), e.oidc)
		}},
		{"clear the public URL", func(e *signInGuardEnv) error {
			local, err := readServerSetting(context.Background(), e.pool, config.AuthLocalPasswordLoginSettingKey)
			if err != nil {
				return err
			}
			return CheckLocalLoginSettingChange(context.Background(), e.pool,
				LocalLoginSettings{LocalPasswordLogin: local, PublicURL: "https://silo.example.test"},
				LocalLoginSettings{LocalPasswordLogin: local})
		}},
	}
	for _, w := range writes {
		t.Run(w.name, func(t *testing.T) {
			t.Run("refused with passwords off", func(t *testing.T) {
				e := newSignInGuardEnv(t)
				e.setSetting(t, config.AuthLocalPasswordLoginSettingKey, "false")
				if err := w.apply(e); !errors.Is(err, ErrSignInProviderRequired) {
					t.Fatalf("err = %v, want ErrSignInProviderRequired", err)
				}
				var bindingOn, installed bool
				if err := e.pool.QueryRow(t.Context(), `SELECT EXISTS (SELECT 1 FROM plugin_installations p
					JOIN plugin_auth_bindings b ON b.plugin_installation_id = p.id AND b.enabled
					WHERE p.id = $1 AND p.enabled), EXISTS (SELECT 1 FROM plugin_installations WHERE id = $1)`,
					e.oidc).Scan(&bindingOn, &installed); err != nil {
					t.Fatal(err)
				}
				if !bindingOn || !installed {
					t.Fatalf("refused write changed the provider: binding on %v, installed %v", bindingOn, installed)
				}
			})
			t.Run("allowed with passwords on", func(t *testing.T) {
				e := newSignInGuardEnv(t)
				e.setSetting(t, config.AuthLocalPasswordLoginSettingKey, "true")
				if err := w.apply(e); err != nil {
					t.Fatalf("err = %v", err)
				}
			})
			t.Run("allowed while a directory provider remains", func(t *testing.T) {
				e := newSignInGuardEnv(t)
				e.authInstallation(t, "guard-ldap", "ldap", "password", true)
				e.setSetting(t, config.AuthLocalPasswordLoginSettingKey, "false")
				if err := w.apply(e); err != nil {
					t.Fatalf("err = %v", err)
				}
			})
		})
	}
}

// TestBreakGlassWithoutPasswordIsNotCountedDB: a break-glass admin counts
// only with a password that signs in (models.User.HasLocalPassword), so
// password sign-in cannot be turned off on the strength of an account with
// its password sign-in on but no password stored. Every account on main has
// a stored hash, so the row is written with SQL; the rule keeps the count
// true once accounts without a password exist.
func TestBreakGlassWithoutPasswordIsNotCountedDB(t *testing.T) {
	e := newSignInGuardEnv(t)
	ctx := t.Context()
	if count, err := usableBreakGlassCount(ctx, e.pool, 0); err != nil || count != 0 {
		t.Skipf("%d usable break-glass accounts already in the database (%v)", count, err)
	}
	glass := e.localAccount(t, "glass-no-password", models.RoleAdmin)
	e.exec(t, `UPDATE users SET break_glass = true, local_password_login_enabled = true, password_hash = NULL WHERE id = $1`, glass.ID)
	stored, err := NewUserRepository(e.pool).GetByID(ctx, glass.ID)
	if err != nil {
		t.Fatal(err)
	}
	if usableBreakGlass(stored) {
		t.Error("an account with no stored password counts as a usable break-glass admin")
	}
	if count, err := usableBreakGlassCount(ctx, e.pool, 0); err != nil || count != 0 {
		t.Fatalf("usable break-glass count = %d, %v; want 0", count, err)
	}
	err = CheckLocalLoginSettingChange(ctx, e.pool,
		LocalLoginSettings{LocalPasswordLogin: "true", PublicURL: "https://silo.example.test"},
		LocalLoginSettings{LocalPasswordLogin: "false", PublicURL: "https://silo.example.test"})
	if !errors.Is(err, ErrBreakGlassRequired) {
		t.Fatalf("turning password sign-in off = %v, want ErrBreakGlassRequired", err)
	}
}

// TestUnlinkNeedsAPasswordThatSignsInDB: an account may disconnect its only
// identity only while its password still signs in, by the same definition
// the break-glass count uses (models.User.HasLocalPassword): password
// sign-in on for the account is not enough without a stored password. Every
// account on main has a stored hash, so the row is written with SQL.
func TestUnlinkNeedsAPasswordThatSignsInDB(t *testing.T) {
	e := newSignInGuardEnv(t)
	ctx := t.Context()
	// Password sign-in on for the server, so only the missing hash refuses.
	e.setSetting(t, config.AuthLocalPasswordLoginSettingKey, "true")
	account := e.localAccount(t, "unlink-no-password", models.RoleUser)
	link, err := insertIdentity(ctx, e.pool, account.ID, e.oidc, e.identity("unlink-no-password-idp"), false, false)
	if err != nil {
		t.Fatal(err)
	}
	e.exec(t, `UPDATE users SET local_password_login_enabled = true, password_hash = NULL WHERE id = $1`, account.ID)
	svc := NewIdentityService(e.pool)
	if can, err := svc.CanUnlinkOwn(ctx, account.ID); err != nil || can {
		t.Fatalf("can unlink with no stored password = %v, %v", can, err)
	}
	if err := svc.UnlinkOwn(ctx, account.ID, link.ID); !errors.Is(err, ErrLastSignInMethod) {
		t.Fatalf("unlink with no stored password = %v, want ErrLastSignInMethod", err)
	}
}
