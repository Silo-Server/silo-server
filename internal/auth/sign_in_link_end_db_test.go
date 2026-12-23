package auth

import (
	"context"
	"errors"
	"strconv"
	"testing"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/models"
)

// Whatever ends a sign-in link ends the app code its redeem left and the
// set-password token it handed out, in the same transaction. Each row
// redeems a link (leaving a live code and token), ends it one way, and
// expects both refused and no link row or link code left. Regression
// guard: a new link, or a password set with the link, used to leave the
// old redeem's code usable, which signed in and replaced the person key.
func TestEndingASignInLinkDB(t *testing.T) {
	env := newKeyEnv(t, "signinlinkend")
	ctx := t.Context()

	admin := env.localAccount(t, "linkend-admin", models.RoleAdmin)
	users := NewUserRepository(env.pool)
	for _, tc := range []struct {
		name string
		end  func(t *testing.T, user *models.User, token string)
	}{
		{"a new link", func(t *testing.T, user *models.User, _ string) { env.issueLink(t, user) }},
		{"a password set with the link", func(t *testing.T, _ *models.User, token string) {
			if _, err := env.signIn.SetPasswordWithSignInLink(ctx, token, "margin fossil quench"); err != nil {
				t.Fatal(err)
			}
		}},
		{"promotion", func(t *testing.T, user *models.User, _ string) {
			if err := users.Update(ctx, user.ID, models.UpdateUserInput{Role: new(models.RoleAdmin)}); err != nil {
				t.Fatal(err)
			}
		}},
		{"disabling, then enabling again", func(t *testing.T, user *models.User, _ string) {
			for _, enabled := range []bool{false, true} {
				if err := users.Update(ctx, user.ID, models.UpdateUserInput{Enabled: new(enabled)}); err != nil {
					t.Fatal(err)
				}
			}
		}},
		{"an administrator setting the password", func(t *testing.T, user *models.User, _ string) {
			if err := users.Update(ctx, user.ID, models.UpdateUserInput{Password: new("admin set password")}); err != nil {
				t.Fatal(err)
			}
		}},
		{"a change of the account's email address", func(t *testing.T, user *models.User, _ string) {
			if err := users.Update(ctx, user.ID, models.UpdateUserInput{Email: new("moved-" + user.Email)}); err != nil {
				t.Fatal(err)
			}
		}},
		{"an administrator signing the account out everywhere", func(t *testing.T, user *models.User, _ string) {
			if _, err := env.svc.sessions.RevokeAsAdmin(ctx, admin.ID, user.ID, nil); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			user := env.localAccount(t, "linkend-"+strconv.Itoa(len(tc.name)), models.RoleUser)
			got := env.linkCode(t, user)
			tc.end(t, user, got.SetPasswordToken)
			if _, _, err := env.redeemCode(t, newTestKey(t), got.AppCode.Code); !errors.Is(err, ErrAppCodeInvalid) {
				t.Fatalf("the earlier link's code: %v", err)
			}
			if _, err := env.signIn.SetPasswordWithSignInLink(ctx, got.SetPasswordToken, "another fine password"); !errors.Is(err, ErrSignInLinkInvalid) {
				t.Fatalf("the earlier link's set-password token: %v", err)
			}
			var links, codes int
			if err := env.pool.QueryRow(ctx, `SELECT
				(SELECT count(*) FROM auth_sign_in_links WHERE user_id = $1 AND redeemed_at IS NOT NULL),
				(SELECT count(*) FROM auth_app_codes WHERE user_id = $1 AND kind = $2)`, user.ID, appCodeKindSignInLink).Scan(&links, &codes); err != nil {
				t.Fatal(err)
			}
			if links != 0 || codes != 0 {
				t.Fatalf("left %d redeemed links and %d link codes", links, codes)
			}
		})
	}
}

// A link to be emailed is stored only if the account still has the address
// the email goes to, compared as sign-in compares addresses. Regression
// guard: the address was read before the link was stored and not checked
// again, so a link could go to an address the account had just dropped.
func TestIssueSignInLinkRejectsChangedEmailDB(t *testing.T) {
	env := newKeyEnv(t, "signinlinkemail")
	user := env.localAccount(t, "linkemail", models.RoleUser)
	for _, tc := range []struct {
		name     string
		expected string
		want     error
	}{
		{"the account's address, in other letter case", "LINKEMAIL-" + env.suffix + "@EXAMPLE.TEST", nil},
		{"an address the account no longer has", "old-" + user.Email, ErrSignInLinkAccountChanged},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := env.signIn.IssueSignInLink(t.Context(), SignInLinkIssue{UserID: user.ID, IssuedBy: user.ID, Delivery: "email", ExpectedEmail: &tc.expected})
			if !errors.Is(err, tc.want) || (tc.want == nil && err != nil) {
				t.Fatalf("issue = %v, want %v", err, tc.want)
			}
		})
	}
}

// A link is allowed for an account exactly when it may sign in with a local
// password on this server, by the rule password sign-in reads: the switch
// on, or the account break-glass. With the switch off, a break-glass
// administrator's link works the password route (no code, as for any
// administrator) and the new password signs in; an ordinary account's or an
// ordinary administrator's is refused at every step and stays unspent.
// Regression guard: a link for a break-glass administrator was refused
// though that account still signs in with a password.
func TestSignInLinkLocalPasswordSwitchDB(t *testing.T) {
	env := newKeyEnv(t, "signinlinkswitch")
	ctx := t.Context()
	off := func(t *testing.T) {
		t.Helper()
		env.setSetting(t, config.AuthLocalPasswordLoginSettingKey, "false")
		t.Cleanup(func() {
			if _, err := env.pool.Exec(context.Background(), `UPDATE server_settings SET value = 'true' WHERE key = $1`, config.AuthLocalPasswordLoginSettingKey); err != nil {
				t.Error(err)
			}
		})
	}

	t.Run("a break-glass administrator", func(t *testing.T) {
		admin := env.localAccount(t, "linkswitch-glass", models.RoleAdmin)
		env.exec(t, `UPDATE users SET break_glass = true WHERE id = $1`, admin.ID)
		off(t)
		issued, err := env.signIn.IssueSignInLink(ctx, SignInLinkIssue{UserID: admin.ID, IssuedBy: admin.ID, Delivery: "link"})
		if err != nil {
			t.Fatalf("make: %v", err)
		}
		got, err := env.signIn.RedeemSignInLink(ctx, issued.Token, true)
		if err != nil || got.AppCode != nil || got.NoCode != NoCodeAdministrator || got.SetPasswordToken == "" {
			t.Fatalf("redeem = %+v, %v", got, err)
		}
		if _, err := env.signIn.SetPasswordWithSignInLink(ctx, got.SetPasswordToken, "break glass chosen"); err != nil {
			t.Fatalf("set-password: %v", err)
		}
		if _, user, err := env.svc.Login(ctx, admin.Username, "break glass chosen", "test", ""); err != nil || user.ID != admin.ID {
			t.Fatalf("sign-in with the new password: %v", err)
		}
	})

	for _, role := range []string{models.RoleUser, models.RoleAdmin} {
		t.Run("an ordinary "+role, func(t *testing.T) {
			user := env.localAccount(t, "linkswitch-"+role, role)
			issued := env.issueLink(t, user)
			off(t)
			if _, err := env.signIn.IssueSignInLink(ctx, SignInLinkIssue{UserID: user.ID, IssuedBy: user.ID}); !errors.Is(err, ErrSignInLinkNeedsProvider) {
				t.Fatalf("make: %v", err)
			}
			if _, err := env.signIn.RedeemSignInLink(ctx, issued.Token, true); !errors.Is(err, ErrSignInLinkNeedsProvider) {
				t.Fatalf("redeem: %v", err)
			}
			var spent bool
			if err := env.pool.QueryRow(ctx, `SELECT redeemed_at IS NOT NULL FROM auth_sign_in_links WHERE user_id = $1`, user.ID).Scan(&spent); err != nil || spent {
				t.Fatalf("link spent = %v (%v), want unspent", spent, err)
			}
		})
	}

	t.Run("an ordinary account's set-password", func(t *testing.T) {
		user := env.localAccount(t, "linkswitch-pw", models.RoleUser)
		got := env.linkCode(t, user)
		off(t)
		if _, err := env.signIn.SetPasswordWithSignInLink(ctx, got.SetPasswordToken, "never accepted"); !errors.Is(err, ErrSignInLinkNeedsProvider) {
			t.Fatalf("set-password: %v", err)
		}
	})
}
