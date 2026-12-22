package auth

import (
	"context"
	"crypto/rand"
	"errors"
	"testing"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/models"
)

// seedSignInLink stores a live sign-in link for the account directly, for an
// account the issue route would refuse one now (local passwords off).
func (e *keyEnv) seedSignInLink(t *testing.T, userID int) {
	t.Helper()
	hash := make([]byte, 32)
	if _, err := rand.Read(hash); err != nil {
		t.Fatal(err)
	}
	e.exec(t, `INSERT INTO auth_sign_in_links (token_hash, user_id, expires_at)
		VALUES ($1, $2, clock_timestamp() + INTERVAL '1 day')`, hash, userID)
}

// switchOffNames runs the app key switch-off's check in a transaction of its
// own under the settings lock, with auth.local_password_login as the write
// leaves it (local), and reports whether the refusal names the account. The
// transaction is rolled back.
func (e *keyEnv) switchOffNames(t *testing.T, id int, local string) bool {
	t.Helper()
	ctx := t.Context()
	tx, err := e.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if err := lockServerSettings(ctx, tx); err != nil {
		t.Fatal(err)
	}
	err = CheckAppKeysOff(ctx, tx, SignInSettingsOf(local, ""))
	// Any other error is the check failing, not a refusal: it must fail the
	// test rather than read as "the account is not named".
	if _, refused := errors.AsType[*AccountsAtRiskError](err); err != nil && !refused {
		t.Fatalf("the switch-off check failed: %v", err)
	}
	return listsAccountErr(err, id)
}

// listedAppKeysOff reads the app keys list as the settings page does and
// answers the account's row, or nil when it is not listed.
func (e *keyEnv) listedAppKeysOff(t *testing.T, id int) *AccountAtRisk {
	t.Helper()
	accounts, err := AccountsAtRisk(t.Context(), e.pool, ChangeAppKeysOff)
	if err != nil {
		t.Fatal(err)
	}
	for i := range accounts {
		if accounts[i].ID == id {
			return &accounts[i]
		}
	}
	return nil
}

// disableAtEnd disables the account when the test ends, so it leaves no
// account at risk for the tests after it.
func (e *keyEnv) disableAtEnd(t *testing.T, id int) {
	t.Cleanup(func() {
		_, _ = e.pool.Exec(context.Background(), `UPDATE users SET enabled = false WHERE id = $1`, id)
	})
}

// keysOnlyAccount seeds an account whose local device key is its only way in.
func (e *keyEnv) keysOnlyAccount(t *testing.T, label string) int {
	t.Helper()
	id := e.riskAccount(t, label, models.RoleUser, false, false)
	e.riskKey(t, id, models.DeviceKeyStatusActive, nil)
	e.disableAtEnd(t, id)
	return id
}

// issueLinkFor makes a sign-in link for the account, with no issuing account.
func (e *keyEnv) issueLinkFor(t *testing.T, id int) IssuedSignInLink {
	t.Helper()
	issued, err := e.signIn.IssueSignInLink(t.Context(), SignInLinkIssue{UserID: id, Delivery: "link"})
	if err != nil {
		t.Fatalf("issue: %v", err)
	}
	return issued
}

// A live, unused sign-in link keeps its account from blocking app keys off,
// judged in the write's own transaction: the list shows the link's expiry
// and the write goes through, even for a link made after the settings page
// read the list. An expired link, a redeemed one, another account's, and one
// the account could not redeem under the settings the write leaves spare
// nobody. Turning local passwords off is not changed by a link. Regression
// guard: the list never filled the link's expiry, so a link made for an
// at-risk account changed nothing and turning app keys off stayed refused.
func TestLiveSignInLinkSparesAppKeysOffDB(t *testing.T) {
	env := newKeyEnv(t, "atrisklink")
	ctx := t.Context()
	env.setSettingRestored(t, config.AuthLocalPasswordLoginSettingKey, "true")
	keysOnly, issue := env.keysOnlyAccount, env.issueLinkFor

	t.Run("a live link fills the expiry and lets the write through", func(t *testing.T) {
		id := keysOnly(t, "link-live")
		issued := issue(t, id)
		row := env.listedAppKeysOff(t, id)
		if row == nil || row.SignInLinkExpiresAt == nil || !row.SignInLinkExpiresAt.Equal(issued.ExpiresAt) {
			t.Fatalf("listed = %+v, want the account with its link's expiry %v", row, issued.ExpiresAt)
		}
		if env.switchOffNames(t, id, "true") {
			t.Fatal("turning app keys off names an account with a live sign-in link")
		}
	})
	t.Run("a link made after the page read the list is honored by the write", func(t *testing.T) {
		id := keysOnly(t, "link-after-read")
		if row := env.listedAppKeysOff(t, id); row == nil || row.SignInLinkExpiresAt != nil {
			t.Fatalf("before the link: listed = %+v, want the account with no link", row)
		}
		issue(t, id)
		if env.switchOffNames(t, id, "true") {
			t.Fatal("the write judged the link as the earlier read saw it")
		}
	})
	for _, tc := range []struct {
		name, label string
		spoil       func(t *testing.T, id int, issued IssuedSignInLink)
	}{
		{"an expired link blocks", "link-expired", func(t *testing.T, id int, _ IssuedSignInLink) {
			env.exec(t, `UPDATE auth_sign_in_links SET expires_at = clock_timestamp() - INTERVAL '1 second' WHERE user_id = $1`, id)
		}},
		{"a redeemed link blocks", "link-redeemed", func(t *testing.T, _ int, issued IssuedSignInLink) {
			if _, err := env.signIn.RedeemSignInLink(ctx, issued.Token, true); err != nil {
				t.Fatalf("redeem: %v", err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := keysOnly(t, tc.label)
			tc.spoil(t, id, issue(t, id))
			if row := env.listedAppKeysOff(t, id); row == nil || row.SignInLinkExpiresAt != nil {
				t.Fatalf("listed = %+v, want the account with no link", row)
			}
			if !env.switchOffNames(t, id, "true") {
				t.Fatal("turning app keys off does not name the account")
			}
		})
	}
	t.Run("another account's link does not spare it", func(t *testing.T) {
		id := keysOnly(t, "link-other")
		issue(t, keysOnly(t, "link-other-holder"))
		if !env.switchOffNames(t, id, "true") {
			t.Fatal("another account's link spared the account")
		}
	})
	for _, tc := range redeemabilityRows(env) {
		t.Run(tc.name, func(t *testing.T) {
			id := tc.seed(t)
			env.seedSignInLink(t, id)
			if got := env.switchOffNames(t, id, tc.local); got != tc.named {
				t.Fatalf("turning app keys off (local passwords %s) names it = %v, want %v", tc.local, got, tc.named)
			}
		})
	}
	t.Run("turning local passwords off is unchanged by a live link", func(t *testing.T) {
		// The provider and break-glass administrator the switch needs before
		// it judges accounts.
		env.addUsableProvider(t)
		glass := env.riskAccount(t, "link-localoff-glass", models.RoleAdmin, true, true)
		env.disableAtEnd(t, glass)
		id := keysOnly(t, "link-localoff")
		issue(t, id)
		err := CheckLocalLoginSettingChange(ctx, env.pool, LocalLoginSettings{LocalPasswordLogin: "true"}, LocalLoginSettings{LocalPasswordLogin: "false"})
		if !listsAccountErr(err, id) {
			t.Fatalf("turning local passwords off = %v, want the account named", err)
		}
		accounts, err := AccountsAtRisk(ctx, env.pool, ChangeLocalPasswordsOff)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, a := range accounts {
			if a.ID != id {
				continue
			}
			found = true
			if a.SignInLinkExpiresAt != nil {
				t.Fatal("the local passwords list filled a sign-in link's expiry")
			}
		}
		if !found {
			t.Fatal("the local passwords list does not name the account")
		}
	})
}

// redeemabilityRow is an account with a live sign-in link, seeded directly,
// and whether a switch-off leaving local passwords as local names it.
type redeemabilityRow struct {
	name, local string
	named       bool
	seed        func(t *testing.T) int
}

// redeemabilityRows are the accounts whose link counts only if they can
// redeem it under the settings the write leaves (signInLinkPolicy): unless
// break-glass, local passwords on and no network provider refusing them.
func redeemabilityRows(env *keyEnv) []redeemabilityRow {
	// Its provider-bound key works whatever the local password setting, so it
	// stays at risk when the same write turns local passwords off.
	providerBound := func(label string) func(t *testing.T) int {
		return func(t *testing.T) int {
			id := env.riskAccount(t, label, models.RoleUser, false, false)
			env.disableAtEnd(t, id)
			identity := env.riskIdentity(t, id, env.installationID, label+"-identity")
			env.riskKey(t, id, models.DeviceKeyStatusActive, &identity)
			return id
		}
	}
	return []redeemabilityRow{
		{name: "a provider-bound key's account, local passwords staying on: spared", local: "true", named: false,
			seed: providerBound("link-bound-on")},
		{name: "the same, the write turning local passwords off: its link can't be redeemed", local: "false", named: true,
			seed: providerBound("link-bound-off")},
		// Its password route is refused while the network provider refuses
		// it (ErrSignInLinkNotPermitted), and its local key still counts.
		{name: "a network provider refuses the account: its link can't be redeemed", local: "true", named: true,
			seed: func(t *testing.T) int {
				network := env.riskProvider(t, "link-network", `["network"]`)
				id := env.keysOnlyAccount(t, "link-network-refused")
				env.refusedIdentity(t, id, network, "link-network-refused-identity", CheckStatusNotPermitted, "")
				return id
			}},
		// A break-glass administrator's key and link both work with local
		// passwords off.
		{name: "a break-glass administrator, the write turning local passwords off: spared", local: "false", named: false,
			seed: func(t *testing.T) int {
				id := env.riskAccount(t, "link-glass", models.RoleAdmin, false, true)
				env.disableAtEnd(t, id)
				env.riskKey(t, id, models.DeviceKeyStatusActive, nil)
				return id
			}},
	}
}

// The person a live link spares can still get in once app keys are off:
// the redeem hands out a set-password token (no app code while keys are
// off), the token sets a password, and the password opens a session. A
// redeemed link alone leaves the account listed, blocking; the password
// takes it off the list. Regression guard: an exemption that strands the
// person it exempts.
func TestSignInLinkRedeemedWhileAppKeysOffDB(t *testing.T) {
	env := newKeyEnv(t, "atrisklinkoff")
	ctx := t.Context()
	env.setSettingRestored(t, config.AuthLocalPasswordLoginSettingKey, "true")
	t.Cleanup(saveSettings(t, env.pool, config.AuthAppKeySignInSettingKey))
	if existing, err := AccountsAtRisk(ctx, env.pool, ChangeAppKeysOff); err != nil {
		t.Fatal(err)
	} else if len(existing) > 0 {
		t.Skipf("%d accounts that sign in only with keys already in the database: the switch-off would be refused", len(existing))
	}
	id := env.keysOnlyAccount(t, "link-keysoff")
	issued := env.issueLinkFor(t, id)

	// The switch-off write: its check and the setting, in one transaction
	// under the settings lock.
	tx, err := env.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if err := lockServerSettings(ctx, tx); err != nil {
		t.Fatal(err)
	}
	if err := CheckAppKeysOff(ctx, tx, SignInSettingsOf("true", "")); err != nil {
		t.Fatalf("turning app keys off with a live link for the account: %v", err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO server_settings (key, value) VALUES ($1, 'false')
		ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value`, config.AuthAppKeySignInSettingKey); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	got, err := env.signIn.RedeemSignInLink(ctx, issued.Token, true)
	if err != nil || got.AppCode != nil || got.NoCode != NoCodeAppKeysOff || got.SetPasswordToken == "" {
		t.Fatalf("redeem with app keys off = %+v, %v; want the set-password token only", got, err)
	}
	if row := env.listedAppKeysOff(t, id); row == nil || row.SignInLinkExpiresAt != nil {
		t.Fatalf("after the redeem, before a password: listed = %+v, want the account, blocking", row)
	}
	const password = "a fine new password"
	if _, err := env.signIn.SetPasswordWithSignInLink(ctx, got.SetPasswordToken, password); err != nil {
		t.Fatalf("set-password: %v", err)
	}
	pair, _, err := env.svc.Login(ctx, env.name("link-keysoff"), password, "browser", "127.0.0.1")
	if err != nil || pair == nil || pair.AccessToken == "" {
		t.Fatalf("password sign-in = %v, %v; want a session", pair, err)
	}
	if row := env.listedAppKeysOff(t, id); row != nil {
		t.Fatalf("with a password: listed = %+v, want it off the list", row)
	}
}
