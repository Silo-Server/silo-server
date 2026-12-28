package auth

import (
	"context"
	"errors"
	"testing"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
)

// groupAccessEnv adds a group mapping to an external sign-in env: access
// groups Fallback, Gold and Copper, and rules gold → Gold, copper → Copper.
type groupAccessEnv struct {
	*externalSignInEnv
	fallback, gold, copper int64
}

func newGroupAccessEnv(t *testing.T, base *externalSignInEnv) *groupAccessEnv {
	t.Helper()
	ctx := t.Context()
	env := &groupAccessEnv{externalSignInEnv: base}
	for _, g := range []struct {
		label string
		id    *int64
	}{{"fallback", &env.fallback}, {"gold", &env.gold}, {"copper", &env.copper}} {
		if err := base.pool.QueryRow(ctx, `INSERT INTO access_groups (name) VALUES ($1) RETURNING id`, base.name(g.label)).Scan(g.id); err != nil {
			t.Fatalf("seed access group: %v", err)
		}
	}
	t.Cleanup(func() {
		cleanup := context.WithoutCancel(ctx)
		_, _ = base.pool.Exec(cleanup, `DELETE FROM plugin_auth_group_mappings WHERE plugin_installation_id = $1`, base.installationID)
		_, _ = base.pool.Exec(cleanup, `DELETE FROM users WHERE username LIKE $1 OR email LIKE $1`, "%"+base.suffix+"%")
		_, _ = base.pool.Exec(cleanup, `DELETE FROM access_groups WHERE id = ANY($1)`, []int64{env.fallback, env.gold, env.copper})
	})
	if _, err := base.pool.Exec(ctx, `UPDATE plugin_auth_bindings SET enabled = true WHERE plugin_installation_id = $1`, base.installationID); err != nil {
		t.Fatal(err)
	}
	if _, err := base.pool.Exec(ctx, `INSERT INTO plugin_auth_group_mappings (plugin_installation_id, state, fallback_access_group_id, source)
		VALUES ($1, 'on', $2, 'src-1')`, base.installationID, env.fallback); err != nil {
		t.Fatalf("seed mapping: %v", err)
	}
	if _, err := base.pool.Exec(ctx, `INSERT INTO plugin_auth_group_rules (plugin_installation_id, position, provider_group_id, access_group_id)
		VALUES ($1, 0, 'gold', $2), ($1, 1, 'copper', $3)`, base.installationID, env.gold, env.copper); err != nil {
		t.Fatalf("seed rules: %v", err)
	}
	return env
}

func membershipOf(ids ...string) *GroupMembership {
	m := &GroupMembership{Source: "src-1", Groups: []ProviderGroup{}}
	for _, id := range ids {
		m.Groups = append(m.Groups, ProviderGroup{ID: id})
	}
	return m
}

func (e *groupAccessEnv) signInWith(t *testing.T, label string, m *GroupMembership) int64 {
	t.Helper()
	identity := e.identity(label)
	identity.GroupMembership = m
	user, err := e.resolve(t, identity, true, 0)
	if err != nil {
		t.Fatalf("sign in: %v", err)
	}
	if user.AccessGroupID == nil {
		t.Fatalf("account %d has no access group", user.ID)
	}
	return *user.AccessGroupID
}

func (e *groupAccessEnv) groupOf(t *testing.T, userID int) (int64, bool) {
	t.Helper()
	var group int64
	var pinned bool
	if err := e.pool.QueryRow(t.Context(), `SELECT access_group_id, access_group_pinned FROM users WHERE id = $1`, userID).Scan(&group, &pinned); err != nil {
		t.Fatal(err)
	}
	return group, pinned
}

func TestExternalSignInGroupAccessDB(t *testing.T) {
	env := newGroupAccessEnv(t, newExternalSignInEnv(t))

	// A new supporter lands in their tier; the first matching rule wins.
	if got := env.signInWith(t, "ada", membershipOf("copper", "gold")); got != env.gold {
		t.Fatalf("new account group = %d, want gold %d", got, env.gold)
	}
	user := env.identityRow(t, env.identity("ada").Subject)
	if _, pinned := env.groupOf(t, user.UserID); pinned {
		t.Fatal("a provider-created account must start unpinned")
	}
	// A tier change at the provider moves the account at the next sign-in.
	if got := env.signInWith(t, "ada", membershipOf("copper")); got != env.copper {
		t.Fatalf("after downgrade group = %d, want copper %d", got, env.copper)
	}
	// Unknown membership keeps what was recorded recently.
	if got := env.signInWith(t, "ada", nil); got != env.copper {
		t.Fatalf("unknown membership moved the account to %d", got)
	}
	// Leaving every mapped group lands in the fallback.
	if got := env.signInWith(t, "ada", membershipOf()); got != env.fallback {
		t.Fatalf("lapsed group = %d, want fallback %d", got, env.fallback)
	}

	// An administrator's pin keeps the account where they put it.
	if _, err := env.pool.Exec(t.Context(), `UPDATE users SET access_group_pinned = true, access_group_id = $2 WHERE id = $1`, user.UserID, env.copper); err != nil {
		t.Fatal(err)
	}
	if got := env.signInWith(t, "ada", membershipOf("gold")); got != env.copper {
		t.Fatalf("pinned account moved to %d", got)
	}

	// Accounts that existed before the mapping (pinned at migration) stay put.
	local := env.localAccount(t, "bert", "user")
	identity := env.identity("bert")
	identity.GroupMembership = membershipOf("gold")
	if _, err := env.resolve(t, identity, true, local.ID); err != nil {
		t.Fatalf("link: %v", err)
	}
	if got, _ := env.groupOf(t, local.ID); got == env.gold {
		t.Fatal("linking moved a pinned account into a tier")
	}
}

// The counts an administrator confirms before turning a provider off or
// uninstalling it match what the release does, and the saved rules place the
// same accounts again once the provider is back on.
func TestGroupMappingReleaseCountsAndResumeDB(t *testing.T) {
	env := newGroupAccessEnv(t, newExternalSignInEnv(t))
	ctx := t.Context()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := env.pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO plugin_capabilities (plugin_installation_id, capability_type, capability_id, metadata)
		VALUES ($1, 'auth_provider.v1', 'oidc', '{"metadata": {"group_membership": true}}')`, env.installationID)
	for label, group := range map[string]string{"ada": "gold", "bo": "none", "cy": "gold", "di": "gold"} {
		env.signInWith(t, label, membershipOf(group))
	}
	userOf := func(label string) int { return env.identityRow(t, env.identity(label).Subject).UserID }
	exec(`UPDATE users SET access_group_pinned = true WHERE id = $1`, userOf("cy"))
	exec(`UPDATE users SET role = 'admin' WHERE id = $1`, userOf("di"))
	read := func() GroupMapping {
		t.Helper()
		m, err := env.resolver.GroupMapping(ctx, env.installationID)
		if err != nil {
			t.Fatal(err)
		}
		return m
	}

	// Ada moves; Bo is in the fallback group already, Cy is pinned, Di is an admin.
	if m := read(); m.LinkedAccounts != 4 || m.ReleaseAccounts != 1 {
		t.Fatalf("linked = %d, release = %d, want 4 and 1", m.LinkedAccounts, m.ReleaseAccounts)
	}
	exec(`UPDATE plugin_auth_bindings SET enabled = false WHERE plugin_installation_id = $1`, env.installationID)

	// While the release is unfinished, an account that the provider switched
	// to already places goes to that provider's rules, not to the fallback.
	var other int
	if err := env.pool.QueryRow(ctx, `INSERT INTO plugin_installations (plugin_id, version, install_path, enabled, update_policy, kind)
		VALUES ($1, '0', '/nonexistent/other', true, 'manual', 'plugin') RETURNING id`, "other-"+env.suffix).Scan(&other); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = env.pool.Exec(context.WithoutCancel(ctx), `DELETE FROM plugin_installations WHERE id = $1`, other)
	})
	exec(`INSERT INTO plugin_auth_bindings (plugin_installation_id, capability_id, enabled) VALUES ($1, 'ldap', true)`, other)
	exec(`INSERT INTO plugin_auth_group_mappings (plugin_installation_id, state, fallback_access_group_id) VALUES ($1, 'on', $2)`, other, env.copper)
	exec(`INSERT INTO plugin_auth_identities (plugin_installation_id, external_subject, user_id) VALUES ($1, 'ada', $2)`, other, userOf("ada"))
	if m := read(); m.LinkedAccounts != 4 || m.ReleaseAccounts != 0 {
		t.Fatalf("with another provider placing Ada: linked = %d, release = %d, want 4 and 0", m.LinkedAccounts, m.ReleaseAccounts)
	}
	exec(`DELETE FROM plugin_installations WHERE id = $1`, other)

	if err := env.resolver.ReleaseGroupMapping(ctx, env.installationID); err != nil {
		t.Fatal(err)
	}
	if got, _ := env.groupOf(t, userOf("ada")); got != env.fallback {
		t.Fatalf("released group = %d, want fallback %d", got, env.fallback)
	}

	exec(`UPDATE plugin_auth_bindings SET enabled = true WHERE plugin_installation_id = $1`, env.installationID)
	m := read()
	if m.State != GroupMappingOff || len(m.Rules) != 2 || m.LinkedAccounts != 4 || m.ReleaseAccounts != 0 {
		t.Fatalf("mapping after the provider is back on = %+v", m)
	}
	if _, err := env.resolver.SaveGroupMapping(ctx, env.installationID, GroupMappingInput{
		Revision: m.Revision, Enabled: true, FallbackGroupID: m.FallbackGroupID, Source: m.Source, Rules: m.Rules}); err != nil {
		t.Fatal(err)
	}
	if got, _ := env.groupOf(t, userOf("ada")); got != env.gold {
		t.Fatalf("resumed group = %d, want gold %d", got, env.gold)
	}
}

func TestIdentityServiceUnlinkReleasesProviderAccessGroupDB(t *testing.T) {
	env := newGroupAccessEnv(t, newExternalSignInEnv(t))
	env.signInWith(t, "fay", membershipOf("gold"))
	row := env.identityRow(t, env.identity("fay").Subject)
	// The tier must not outlive the identity that granted it.
	if err := NewIdentityService(env.pool).AdminUnlink(t.Context(), row.UserID, row.ID, 0, false); err != nil {
		t.Fatalf("unlink: %v", err)
	}
	if got, _ := env.groupOf(t, row.UserID); got != env.fallback {
		t.Fatalf("after unlink group = %d, want fallback %d", got, env.fallback)
	}
}

// A provider refusal on re-check moves an account its rules manage to the
// fallback group at once. The person may still sign in with a password, and
// the provider no longer vouches for them, so no later answer without groups
// or scheduled pass may bring the old tier back.
func TestProviderRecheckGroupAccessRefusalFallsBackDB(t *testing.T) {
	env := newRecheckEnv(t, "rue", "rt-1")
	groups := newGroupAccessEnv(t, env.externalSignInEnv)
	ctx := t.Context()
	if _, err := env.pool.Exec(ctx, `UPDATE users SET access_group_pinned = false, local_password_login_enabled = true WHERE id = $1`, env.user.ID); err != nil {
		t.Fatal(err)
	}
	env.checker.respond = func(context.Context, *pluginv1.CheckAccountRequest) (*pluginv1.CheckAccountResponse, error) {
		return &pluginv1.CheckAccountResponse{
			Status: pluginv1.CheckAccountStatus_CHECK_ACCOUNT_STATUS_ACTIVE,
			Account: &pluginv1.AuthenticateResponse{GroupMembership: &pluginv1.AuthGroupMembership{
				Source: "src-1", Groups: []*pluginv1.AuthGroup{{Id: "gold"}}}},
		}, nil
	}
	_, refresh := env.session(t, true)
	env.makeDue(t)
	if _, err := env.svc.Refresh(ctx, refresh); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	if got, _ := groups.groupOf(t, env.user.ID); got != groups.gold {
		t.Fatalf("after re-check group = %d, want gold %d", got, groups.gold)
	}

	env.checker.respond = answer(pluginv1.CheckAccountStatus_CHECK_ACCOUNT_STATUS_NOT_PERMITTED, "")
	_, refresh = env.session(t, true)
	env.makeDue(t)
	if _, err := env.svc.Refresh(ctx, refresh); !errors.Is(err, ErrSessionRevoked) {
		t.Fatalf("refresh = %v, want ErrSessionRevoked", err)
	}
	if got, _ := groups.groupOf(t, env.user.ID); got != groups.fallback {
		t.Fatalf("after refusal group = %d, want fallback %d", got, groups.fallback)
	}

	// The provider stops answering, and the scheduled pass places the
	// account again (pending): the membership recorded before the refusal
	// grants nothing.
	env.checker.respond = answer(pluginv1.CheckAccountStatus_CHECK_ACCOUNT_STATUS_UNAVAILABLE, "")
	if _, err := env.pool.Exec(ctx, `UPDATE users SET access_group_assignment_pending = true WHERE id = $1`, env.user.ID); err != nil {
		t.Fatal(err)
	}
	env.makeDue(t)
	if _, err := NewProviderRecheck(env.resolver, fakeCheckerSource{checker: env.checker}).RecheckIdleIdentities(ctx); err != nil {
		t.Fatalf("scheduled pass: %v", err)
	}
	if got, _ := groups.groupOf(t, env.user.ID); got != groups.fallback {
		t.Fatalf("after the refusal, a later pass moved the account to %d, want fallback %d", got, groups.fallback)
	}
}
