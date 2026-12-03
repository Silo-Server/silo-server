package auth

import (
	"context"
	"errors"
	"strconv"
	"testing"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/models"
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

func TestExternalSignInGroupAccessSourceChangeLeavesGroupsDB(t *testing.T) {
	env := newGroupAccessEnv(t, newExternalSignInEnv(t))
	env.signInWith(t, "dora", membershipOf("gold"))
	env.signInWith(t, "cleo", membershipOf("gold"))
	other := membershipOf()
	other.Source = "src-2"
	if got := env.signInWith(t, "cleo", other); got != env.gold {
		t.Fatalf("membership from another group source moved the account to %d", got)
	}
	// Until an administrator confirms the new source, Dora's recorded
	// groups still match the rules' source.
	if got := env.signInWith(t, "dora", nil); got != env.gold {
		t.Fatalf("unconfirmed source change moved dora to %d", got)
	}
	// An account the provider creates meanwhile has no tier to keep.
	if got := env.signInWith(t, "eli", other); got != env.fallback {
		t.Fatalf("new account during a source change = %d, want fallback %d", got, env.fallback)
	}
	// The wait doesn't stop expiry: once Cleo's groups are older than the
	// session age, she drops to the fallback like any stale membership.
	cleo := env.identityRow(t, env.identity("cleo").Subject)
	if _, err := env.pool.Exec(t.Context(), `UPDATE plugin_auth_identities SET group_membership_seen_at = NOW() - INTERVAL '400 days' WHERE id = $1`, cleo.ID); err != nil {
		t.Fatal(err)
	}
	if got := env.signInWith(t, "cleo", nil); got != env.fallback {
		t.Fatalf("stale membership during a source change = %d, want fallback %d", got, env.fallback)
	}
	// Once confirmed, groups recorded from the old source are unknown.
	if _, err := env.pool.Exec(t.Context(), `UPDATE plugin_auth_group_mappings SET source = 'src-2' WHERE plugin_installation_id = $1`, env.installationID); err != nil {
		t.Fatal(err)
	}
	if got := env.signInWith(t, "dora", nil); got != env.fallback {
		t.Fatalf("old-source groups after confirmation = %d, want fallback %d", got, env.fallback)
	}
}

// A provider-created account starts in the fallback group, so a first group
// sync that fails during an unconfirmed source change can't leave it in the
// server default: the scheduled pass won't place it until the source is
// confirmed.
func TestExternalSignInGroupAccessNewAccountStartsInFallbackDB(t *testing.T) {
	env := newGroupAccessEnv(t, newExternalSignInEnv(t))
	identity := env.identity("kit")
	fn := "test_refuse_group_write_" + env.suffix
	if _, err := env.pool.Exec(t.Context(), `CREATE FUNCTION `+fn+`() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN RAISE EXCEPTION 'test: access group write refused'; END $$;
		CREATE TRIGGER `+fn+` BEFORE UPDATE ON users FOR EACH ROW
			WHEN (NEW.email = '`+identity.Email+`' AND NEW.access_group_id IS DISTINCT FROM OLD.access_group_id)
			EXECUTE FUNCTION `+fn+`()`); err != nil {
		t.Fatal(err)
	}
	dropTrigger := func() {
		_, _ = env.pool.Exec(context.WithoutCancel(t.Context()), `DROP TRIGGER IF EXISTS `+fn+` ON users; DROP FUNCTION IF EXISTS `+fn+`()`)
	}
	t.Cleanup(dropTrigger)

	other := membershipOf("gold")
	other.Source = "src-2"
	identity.GroupMembership = other
	user, err := env.resolve(t, identity, true, 0)
	if err != nil {
		t.Fatalf("sign in: %v", err)
	}
	if got, _ := env.groupOf(t, user.ID); got != env.fallback {
		t.Fatalf("new account after a failed first sync = %d, want fallback %d", got, env.fallback)
	}
	dropTrigger()
	if err := env.resolver.SweepProviderAccessGroups(t.Context(), map[string]int{}); err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if got, _ := env.groupOf(t, user.ID); got != env.fallback {
		t.Fatalf("new account after the scheduled pass = %d, want fallback %d", got, env.fallback)
	}
}

func TestExternalSignInGroupAccessBindsFirstSourceDB(t *testing.T) {
	env := newGroupAccessEnv(t, newExternalSignInEnv(t))
	if _, err := env.pool.Exec(t.Context(), `UPDATE plugin_auth_group_mappings SET source = '' WHERE plugin_installation_id = $1`, env.installationID); err != nil {
		t.Fatal(err)
	}
	if got := env.signInWith(t, "finn", membershipOf("gold")); got != env.gold {
		t.Fatalf("first sign-in group = %d, want gold %d", got, env.gold)
	}
	// The rules now belong to src-1, so a gold group from elsewhere waits.
	other := membershipOf("copper")
	other.Source = "src-2"
	if got := env.signInWith(t, "finn", other); got != env.gold {
		t.Fatalf("membership from an unbound namespace moved the account to %d", got)
	}
}

func TestExternalSignInGroupAccessIgnoresOlderAnswerDB(t *testing.T) {
	env := newGroupAccessEnv(t, newExternalSignInEnv(t))
	env.signInWith(t, "dina", membershipOf("gold"))
	row := env.identityRow(t, env.identity("dina").Subject)
	newer, err := takeAnswerFence(t.Context(), env.pool)
	if err != nil {
		t.Fatal(err)
	}
	if err := recordGroupMembership(t.Context(), env.pool, row.ID, membershipOf("copper"), newer); err != nil {
		t.Fatal(err)
	}
	if err := recordGroupMembership(t.Context(), env.pool, row.ID, membershipOf("gold"), newer-1); err != nil {
		t.Fatal(err)
	}
	stored, err := readGroupMembership(t.Context(), env.pool, row.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !stored.Membership.Has("copper") || stored.Membership.Has("gold") {
		t.Fatalf("an older answer replaced the newer membership: %+v", stored.Membership)
	}
}

func TestProviderRecheckGroupAccessDB(t *testing.T) {
	env := newRecheckEnv(t, "erin", "rt-1")
	groups := newGroupAccessEnv(t, env.externalSignInEnv)
	if _, err := env.pool.Exec(t.Context(), `UPDATE users SET access_group_pinned = false WHERE id = $1`, env.user.ID); err != nil {
		t.Fatal(err)
	}
	var sawRequired bool
	env.checker.respond = func(_ context.Context, req *pluginv1.CheckAccountRequest) (*pluginv1.CheckAccountResponse, error) {
		sawRequired = req.GetGroupMembershipRequired()
		return &pluginv1.CheckAccountResponse{
			Status: pluginv1.CheckAccountStatus_CHECK_ACCOUNT_STATUS_ACTIVE,
			Account: &pluginv1.AuthenticateResponse{GroupMembership: &pluginv1.AuthGroupMembership{
				Source: "src-1", Groups: []*pluginv1.AuthGroup{{Id: "gold"}}}},
		}, nil
	}
	_, refresh := env.session(t, true)
	env.makeDue(t)
	if _, err := env.svc.Refresh(t.Context(), refresh); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	if !sawRequired {
		t.Error("the re-check of a provider-managed account did not ask for its groups")
	}
	if got, _ := groups.groupOf(t, env.user.ID); got != groups.gold {
		t.Fatalf("after re-check group = %d, want gold %d", got, groups.gold)
	}

	// The provider stops confirming groups: the tier lasts until the
	// membership is older than the absolute session age, then falls back.
	env.checker.respond = answer(pluginv1.CheckAccountStatus_CHECK_ACCOUNT_STATUS_UNSUPPORTED, "")
	t.Cleanup(saveSettings(t, env.pool, config.AuthRefreshTokenExpirySettingKey))
	env.setSetting(t, config.AuthRefreshTokenExpirySettingKey, "24h")
	if _, err := env.pool.Exec(t.Context(), `UPDATE plugin_auth_identities SET group_membership_seen_at = NOW() - INTERVAL '25 hours' WHERE id = $1`, env.identityID); err != nil {
		t.Fatal(err)
	}
	_, refresh = env.session(t, true)
	env.makeDue(t)
	if _, err := env.svc.Refresh(t.Context(), refresh); err != nil && !errors.Is(err, ErrSessionRevoked) {
		t.Fatalf("refresh: %v", err)
	}
	if got, _ := groups.groupOf(t, env.user.ID); got != groups.fallback {
		t.Fatalf("stale membership kept group %d, want fallback %d", got, groups.fallback)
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

func TestProviderRecheckGroupAccessSweepAndReleaseDB(t *testing.T) {
	env := newGroupAccessEnv(t, newExternalSignInEnv(t))
	recheck := NewProviderRecheck(env.resolver, fakeCheckerSource{checker: &fakeChecker{respond: answer(pluginv1.CheckAccountStatus_CHECK_ACCOUNT_STATUS_UNSUPPORTED, "")}})
	env.signInWith(t, "gus", membershipOf("gold"))
	env.signInWith(t, "hal", membershipOf("copper"))
	gus := env.identityRow(t, env.identity("gus").Subject)
	hal := env.identityRow(t, env.identity("hal").Subject)

	// Gus's groups were last confirmed long ago and nobody signs in: the
	// scheduled pass drops him to the fallback without a provider answer.
	if _, err := env.pool.Exec(t.Context(), `UPDATE plugin_auth_identities SET group_membership_seen_at = NOW() - INTERVAL '400 days' WHERE id = $1`, gus.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := recheck.RecheckIdleIdentities(t.Context()); err != nil {
		t.Fatalf("scheduled pass: %v", err)
	}
	if got, _ := env.groupOf(t, gus.UserID); got != env.fallback {
		t.Fatalf("stale account group = %d, want fallback %d", got, env.fallback)
	}
	if got, _ := env.groupOf(t, hal.UserID); got != env.copper {
		t.Fatalf("current account moved to %d", got)
	}

	// Turning the provider off empties its tiers now, except pinned accounts.
	pinned := env.localAccount(t, "ivy", "user")
	identity := env.identity("ivy")
	if _, err := env.resolve(t, identity, true, pinned.ID); err != nil {
		t.Fatalf("link: %v", err)
	}
	if _, err := env.pool.Exec(t.Context(), `UPDATE users SET access_group_id = $2 WHERE id = $1`, pinned.ID, env.gold); err != nil {
		t.Fatal(err)
	}
	// A write to another binding while this one stays enabled (an edit of a
	// disabled binding) releases nothing.
	if err := env.resolver.ReleaseGroupMapping(t.Context(), env.installationID); err != nil {
		t.Fatalf("release: %v", err)
	}
	if got, _ := env.groupOf(t, hal.UserID); got != env.copper {
		t.Fatalf("release with the provider still on moved the account to %d", got)
	}
	if _, err := env.pool.Exec(t.Context(), `UPDATE plugin_auth_bindings SET enabled = false WHERE plugin_installation_id = $1`, env.installationID); err != nil {
		t.Fatal(err)
	}
	if err := env.resolver.ReleaseGroupMapping(t.Context(), env.installationID); err != nil {
		t.Fatalf("release: %v", err)
	}
	if got, _ := env.groupOf(t, hal.UserID); got != env.fallback {
		t.Fatalf("released account group = %d, want fallback %d", got, env.fallback)
	}
	if got, _ := env.groupOf(t, pinned.ID); got != env.gold {
		t.Fatalf("pinned account moved to %d on release", got)
	}
	var state string
	if err := env.pool.QueryRow(t.Context(), `SELECT state FROM plugin_auth_group_mappings WHERE plugin_installation_id = $1`, env.installationID).Scan(&state); err != nil || state != GroupMappingOff {
		t.Fatalf("mapping state = %q, %v; want off", state, err)
	}
	// While off, sign-ins assign nothing.
	if got := env.signInWith(t, "hal", membershipOf("gold")); got != env.fallback {
		t.Fatalf("sign-in with the mapping off moved the account to %d", got)
	}
}

func TestGroupMappingReleaseResumesDB(t *testing.T) {
	env := newGroupAccessEnv(t, newExternalSignInEnv(t))
	env.signInWith(t, "jo", membershipOf("gold"))
	jo := env.identityRow(t, env.identity("jo").Subject)
	inUse := func() bool {
		t.Helper()
		got, err := env.resolver.GroupMappingInUse(t.Context(), env.installationID)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	// A release interrupted after it marked the mapping, with the provider
	// still enabled: the mapping is still in use, so an uninstall releases
	// it, and the next release finishes it.
	if _, err := env.pool.Exec(t.Context(), `UPDATE plugin_auth_group_mappings SET state = 'releasing' WHERE plugin_installation_id = $1`, env.installationID); err != nil {
		t.Fatal(err)
	}
	if !inUse() {
		t.Fatal("a releasing mapping is not in use")
	}
	if err := env.resolver.ReleaseGroupMapping(t.Context(), env.installationID); err != nil {
		t.Fatalf("release: %v", err)
	}
	if got, _ := env.groupOf(t, jo.UserID); got != env.fallback {
		t.Fatalf("account after the resumed release = %d, want fallback %d", got, env.fallback)
	}
	var state string
	if err := env.pool.QueryRow(t.Context(), `SELECT state FROM plugin_auth_group_mappings WHERE plugin_installation_id = $1`, env.installationID).Scan(&state); err != nil || state != GroupMappingOff {
		t.Fatalf("mapping state = %q, %v; want off", state, err)
	}
	if inUse() {
		t.Fatal("a mapping that is off is in use")
	}
}

func TestProviderRecheckGroupAccessIdleAccountsDB(t *testing.T) {
	env := newGroupAccessEnv(t, newExternalSignInEnv(t))
	checker := &fakeChecker{respond: func(context.Context, *pluginv1.CheckAccountRequest) (*pluginv1.CheckAccountResponse, error) {
		return &pluginv1.CheckAccountResponse{
			Status: pluginv1.CheckAccountStatus_CHECK_ACCOUNT_STATUS_ACTIVE,
			Account: &pluginv1.AuthenticateResponse{GroupMembership: &pluginv1.AuthGroupMembership{
				Source: "src-1", Groups: []*pluginv1.AuthGroup{{Id: "copper"}}}},
		}, nil
	}}
	recheck := NewProviderRecheck(env.resolver, fakeCheckerSource{checker: checker})
	env.signInWith(t, "jo", membershipOf("gold"))
	jo := env.identityRow(t, env.identity("jo").Subject)

	// Jo holds no session or API key. Saving the rules asks for a re-check,
	// and the scheduled pass picks the account up anyway.
	if err := pgx.BeginFunc(t.Context(), env.pool, func(tx pgx.Tx) error {
		return requestGroupRecheck(t.Context(), tx, env.installationID, nil, false)
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := recheck.RecheckIdleIdentities(t.Context()); err != nil {
		t.Fatalf("scheduled pass: %v", err)
	}
	if checker.callCount() == 0 {
		t.Fatal("the scheduled pass skipped a provider-managed account without credentials")
	}
	if got, _ := env.groupOf(t, jo.UserID); got != env.copper {
		t.Fatalf("after re-check group = %d, want copper %d", got, env.copper)
	}
}

// A provider turned off by a path that doesn't release its mapping, such as
// declarative provisioning, is released by the scheduled pass.
func TestProviderRecheckGroupAccessReleasesInactiveProviderDB(t *testing.T) {
	env := newGroupAccessEnv(t, newExternalSignInEnv(t))
	recheck := NewProviderRecheck(env.resolver, fakeCheckerSource{checker: &fakeChecker{respond: answer(pluginv1.CheckAccountStatus_CHECK_ACCOUNT_STATUS_UNSUPPORTED, "")}})
	env.signInWith(t, "kit", membershipOf("gold"))
	kit := env.identityRow(t, env.identity("kit").Subject)
	if _, err := env.pool.Exec(t.Context(), `UPDATE plugin_auth_bindings SET enabled = false WHERE plugin_installation_id = $1`, env.installationID); err != nil {
		t.Fatal(err)
	}
	if due, err := recheck.IdleRecheckDue(t.Context()); err != nil || !due {
		t.Fatalf("IdleRecheckDue = %v, %v; want due for the unreleased mapping", due, err)
	}
	if _, err := recheck.RecheckIdleIdentities(t.Context()); err != nil {
		t.Fatalf("scheduled pass: %v", err)
	}
	if got, _ := env.groupOf(t, kit.UserID); got != env.fallback {
		t.Fatalf("account of a disabled provider = %d, want fallback %d", got, env.fallback)
	}
	var state string
	if err := env.pool.QueryRow(t.Context(), `SELECT state FROM plugin_auth_group_mappings WHERE plugin_installation_id = $1`, env.installationID).Scan(&state); err != nil || state != GroupMappingOff {
		t.Fatalf("mapping state = %q, %v; want off", state, err)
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

// waitBlockedBy waits until a backend running a query LIKE pattern waits
// for a lock that holder's transaction holds. Matching the holder's backend
// keeps another test run on the same database from satisfying the wait.
func (e *groupAccessEnv) waitBlockedBy(t *testing.T, holder pgx.Tx, pattern, failure string) {
	t.Helper()
	ctx := t.Context()
	var holderPID int
	if err := holder.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&holderPID); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		var waiting bool
		if err := e.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity
			WHERE $1 = ANY(pg_blocking_pids(pid)) AND query LIKE $2)`, holderPID, pattern).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal(failure)
		}
		time.Sleep(20 * time.Millisecond) //nolint:forbidigo // polls pg_stat_activity until the backend waits for holder's lock.
	}
}

// A first sign-in reads the mapping without a lock when it creates the
// account. When an administrator turns the rules off with another fallback
// group before the sign-in places the account, and the release finishes
// before the sign-in commits (so it never saw the account), the account ends
// in the new fallback group, as the release would have put it.
// signInDuringMappingChange creates an account by signing in as identity
// while an administrator's change to the mapping (an UPDATE of the mapping
// row, with $1 the installation and args from $2) commits between the
// sign-in's unlocked read of the mapping and its sync, and returns the
// account's group.
func (e *groupAccessEnv) signInDuringMappingChange(t *testing.T, identity ExternalIdentity, change string, args ...any) int64 {
	t.Helper()
	ctx := t.Context()
	holder, err := e.pool.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = holder.Rollback(context.Background()) })
	if _, err := holder.Exec(ctx, `SELECT 1 FROM plugin_auth_group_mappings WHERE plugin_installation_id = $1 FOR UPDATE`, e.installationID); err != nil {
		t.Fatal(err)
	}
	type result struct {
		user *models.User
		err  error
	}
	done := make(chan result, 1)
	go func() {
		user, _, err := e.resolver.Resolve(ctx, ResolveInput{InstallationID: e.installationID, AutoProvision: true, Identity: identity})
		done <- result{user, err}
	}()
	e.waitBlockedBy(t, holder, "%plugin_auth_group_mappings m WHERE%FOR SHARE OF m%", "the sign-in never waited for the mapping")
	if _, err := holder.Exec(ctx, change, append([]any{e.installationID}, args...)...); err != nil {
		t.Fatal(err)
	}
	if err := holder.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	got := <-done
	if got.err != nil {
		t.Fatalf("sign in: %v", got.err)
	}
	group, _ := e.groupOf(t, got.user.ID)
	return group
}

func TestExternalSignInGroupAccessNewAccountDuringTurnOffDB(t *testing.T) {
	env := newGroupAccessEnv(t, newExternalSignInEnv(t))
	identity := env.identity("lee")
	identity.GroupMembership = membershipOf("gold")
	if group := env.signInDuringMappingChange(t, identity, `UPDATE plugin_auth_group_mappings
		SET state = 'off', fallback_access_group_id = $2, revision = revision + 1 WHERE plugin_installation_id = $1`, env.copper); group != env.copper {
		t.Fatalf("new account group = %d, want the new fallback %d", group, env.copper)
	}
}

// The sign-in reads the mapping as off, so it creates the account in the
// server default; an administrator turns the rules on before its sync, and
// the provider's groups come from another source than the rules'. The
// account has no tier to keep, so it gets the fallback group.
func TestExternalSignInGroupAccessNewAccountDuringTurnOnDB(t *testing.T) {
	env := newGroupAccessEnv(t, newExternalSignInEnv(t))
	if _, err := env.pool.Exec(t.Context(), `UPDATE plugin_auth_group_mappings SET state = 'off' WHERE plugin_installation_id = $1`, env.installationID); err != nil {
		t.Fatal(err)
	}
	identity := env.identity("mo")
	identity.GroupMembership = membershipOf("gold")
	identity.GroupMembership.Source = "src-2"
	if group := env.signInDuringMappingChange(t, identity, `UPDATE plugin_auth_group_mappings
		SET state = 'on', revision = revision + 1 WHERE plugin_installation_id = $1`); group != env.fallback {
		t.Fatalf("new account group = %d, want fallback %d", group, env.fallback)
	}
}

// A provider turned off by a path that didn't release it is turned back on
// while the scheduled pass finishes its release, and a sign-in holding the
// mapping places an account in a tier. The pass must not turn the rules off
// over that account.
func TestGroupMappingFinishReleaseYieldsToReactivationDB(t *testing.T) {
	env := newGroupAccessEnv(t, newExternalSignInEnv(t))
	ctx := t.Context()
	env.signInWith(t, "nia", membershipOf())
	nia := env.identityRow(t, env.identity("nia").Subject).UserID
	setBinding := func(enabled bool) {
		t.Helper()
		if _, err := env.pool.Exec(ctx, `UPDATE plugin_auth_bindings SET enabled = $2 WHERE plugin_installation_id = $1`, env.installationID, enabled); err != nil {
			t.Fatal(err)
		}
	}
	setBinding(false)
	placement, err := env.pool.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = placement.Rollback(context.Background()) })
	if _, err := placement.Exec(ctx, `SELECT 1 FROM plugin_auth_group_mappings WHERE plugin_installation_id = $1 FOR SHARE`, env.installationID); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- env.resolver.finishReleases(ctx, nil) }()
	env.waitBlockedBy(t, placement, "%plugin_auth_group_mappings gm%", "the release never waited for the placement")
	setBinding(true)
	if _, err := placement.Exec(ctx, `UPDATE users SET access_group_id = $2 WHERE id = $1`, nia, env.gold); err != nil {
		t.Fatal(err)
	}
	if err := placement.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatalf("finish releases: %v", err)
	}
	var state string
	if err := env.pool.QueryRow(ctx, `SELECT state FROM plugin_auth_group_mappings WHERE plugin_installation_id = $1`, env.installationID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if group, _ := env.groupOf(t, nia); state != GroupMappingOn || group != env.gold {
		t.Fatalf("mapping %s with nia in %d; want the rules still on and nia in gold %d", state, group, env.gold)
	}
}

// switchToProviderB turns provider A (the env's installation) off with its
// release started but delayed, and adds provider B, an enabled sign-in
// provider without rules. It returns B and a func that links an account at B
// with gold in the given source.
func (e *groupAccessEnv) switchToProviderB(t *testing.T) (int, func(label string, userID int, source string)) {
	t.Helper()
	ctx := t.Context()
	if _, err := e.pool.Exec(ctx, `UPDATE plugin_auth_bindings SET enabled = false WHERE plugin_installation_id = $1`, e.installationID); err != nil {
		t.Fatal(err)
	}
	if started, err := e.resolver.startRelease(ctx, e.installationID); err != nil || !started {
		t.Fatalf("start release = %v, %v", started, err)
	}
	var b int
	if err := e.pool.QueryRow(ctx, `INSERT INTO plugin_installations (plugin_id, version, install_path, enabled, update_policy, kind)
		VALUES ($1, '0', '/nonexistent/external-sign-in-test', true, 'manual', 'plugin') RETURNING id`,
		"external-sign-in-b-"+e.suffix).Scan(&b); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup := context.WithoutCancel(ctx)
		_, _ = e.pool.Exec(cleanup, `DELETE FROM plugin_auth_group_mappings WHERE plugin_installation_id = $1`, b)
		_, _ = e.pool.Exec(cleanup, `DELETE FROM plugin_installations WHERE id = $1`, b)
	})
	if _, err := e.pool.Exec(ctx, `INSERT INTO plugin_auth_bindings (plugin_installation_id, capability_id, enabled) VALUES ($1, 'oidc', true)`, b); err != nil {
		t.Fatal(err)
	}
	return b, func(label string, userID int, source string) {
		t.Helper()
		identity := e.identity(label + "-b")
		identity.GroupMembership = membershipOf("gold")
		identity.GroupMembership.Source = source
		if _, _, err := e.resolver.Resolve(ctx, ResolveInput{InstallationID: b, Identity: identity, LinkingUserID: userID}); err != nil {
			t.Fatalf("link %s at B: %v", label, err)
		}
	}
}

// mappingState reads the state of an installation's mapping.
func (e *groupAccessEnv) mappingState(t *testing.T, installationID int) string {
	t.Helper()
	var state string
	if err := e.pool.QueryRow(t.Context(), `SELECT state FROM plugin_auth_group_mappings WHERE plugin_installation_id = $1`, installationID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	return state
}

// Provider A is switched off and its release is delayed; provider B, which
// replaced it, places a shared account (ola). Another account (pia) was
// linked at B before B had rules, so B never placed it. Quinn was linked at
// B last, and B now reads groups from another source than its rules were
// written for, so B left quinn's group as it was. Whether A's release resumes or the
// sweep finishes it, each account gets B's group, not A's fallback or A's
// tier, and A's mapping turns off.
func TestGroupMappingReleaseLeavesAccountAnotherProviderAssignsDB(t *testing.T) {
	for _, finish := range []string{"release", "sweep"} {
		t.Run(finish, func(t *testing.T) {
			env := newGroupAccessEnv(t, newExternalSignInEnv(t))
			ctx := t.Context()
			env.signInWith(t, "ola", membershipOf("gold"))
			env.signInWith(t, "pia", membershipOf("gold"))
			env.signInWith(t, "quinn", membershipOf("gold"))
			ola := env.identityRow(t, env.identity("ola").Subject).UserID
			pia := env.identityRow(t, env.identity("pia").Subject).UserID
			quinn := env.identityRow(t, env.identity("quinn").Subject).UserID
			b, linkAtB := env.switchToProviderB(t)
			linkAtB("pia", pia, "src-1")
			if _, err := env.pool.Exec(ctx, `INSERT INTO plugin_auth_group_mappings (plugin_installation_id, state, fallback_access_group_id, source)
				VALUES ($1, 'on', $2, 'src-1')`, b, env.copper); err != nil {
				t.Fatal(err)
			}
			linkAtB("ola", ola, "src-1")
			if got, _ := env.groupOf(t, ola); got != env.copper {
				t.Fatalf("after B placed ola group = %d, want B's fallback %d", got, env.copper)
			}
			linkAtB("quinn", quinn, "src-2")
			if got, _ := env.groupOf(t, quinn); got != env.gold {
				t.Fatalf("after a source change at B quinn = %d, want left in gold %d", got, env.gold)
			}

			if finish == "release" {
				if err := env.resolver.ReleaseGroupMapping(ctx, env.installationID); err != nil {
					t.Fatalf("release A: %v", err)
				}
				// The direct release alone hands every account to B.
				for label, id := range map[string]int{"ola": ola, "pia": pia, "quinn": quinn} {
					if got, _ := env.groupOf(t, id); got != env.copper {
						t.Errorf("after A's direct release %s in %d, want B's fallback %d", label, got, env.copper)
					}
				}
			}
			if err := env.resolver.SweepProviderAccessGroups(ctx, map[string]int{}); err != nil {
				t.Fatalf("sweep: %v", err)
			}
			if state := env.mappingState(t, env.installationID); state != GroupMappingOff {
				t.Fatalf("A's mapping %s, want off", state)
			}
			for label, id := range map[string]int{"ola": ola, "pia": pia, "quinn": quinn} {
				if got, _ := env.groupOf(t, id); got != env.copper {
					t.Errorf("%s in %d, want B's fallback %d", label, got, env.copper)
				}
			}
		})
	}
}

// Provider A is switched off with its release delayed, and provider B, whose
// rules give gold, places the shared account (ray) in gold. B then refuses
// ray on re-check, which drops ray to B's fallback group. When A's release
// resumes, or the sweep finishes it, ray stays in B's fallback group: the
// hand-over to B must not restore the tier B recorded before the refusal.
func TestGroupMappingReleaseAfterOtherProviderRefusesDB(t *testing.T) {
	for _, finish := range []string{"release", "sweep"} {
		t.Run(finish, func(t *testing.T) {
			env := newGroupAccessEnv(t, newExternalSignInEnv(t))
			ctx := t.Context()
			env.signInWith(t, "ray", membershipOf("gold"))
			ray := env.identityRow(t, env.identity("ray").Subject).UserID
			b, linkAtB := env.switchToProviderB(t)
			if _, err := env.pool.Exec(ctx, `INSERT INTO plugin_auth_group_mappings (plugin_installation_id, state, fallback_access_group_id, source)
				VALUES ($1, 'on', $2, 'src-1')`, b, env.copper); err != nil {
				t.Fatal(err)
			}
			if _, err := env.pool.Exec(ctx, `INSERT INTO plugin_auth_group_rules (plugin_installation_id, position, provider_group_id, access_group_id)
				VALUES ($1, 0, 'gold', $2)`, b, env.gold); err != nil {
				t.Fatal(err)
			}
			linkAtB("ray", ray, "src-1")
			if got, _ := env.groupOf(t, ray); got != env.gold {
				t.Fatalf("after B placed ray group = %d, want B's gold %d", got, env.gold)
			}

			atB, err := identityBySubject(ctx, env.pool, b, env.identity("ray-b").Subject)
			if err != nil {
				t.Fatal(err)
			}
			recheck := NewProviderRecheck(env.resolver, fakeCheckerSource{checker: &fakeChecker{respond: answer(pluginv1.CheckAccountStatus_CHECK_ACCOUNT_STATUS_NOT_PERMITTED, "")}})
			if checkStatus, _, err := recheck.recheck(ctx, atB, 0, false); err != nil || checkStatus != CheckStatusNotPermitted {
				t.Fatalf("B's re-check = %q, %v; want not_permitted", checkStatus, err)
			}
			if got, _ := env.groupOf(t, ray); got != env.copper {
				t.Fatalf("after B refused ray group = %d, want B's fallback %d", got, env.copper)
			}

			if finish == "release" {
				if err := env.resolver.ReleaseGroupMapping(ctx, env.installationID); err != nil {
					t.Fatalf("release A: %v", err)
				}
				// The direct release alone leaves Ray in B's fallback.
				if got, _ := env.groupOf(t, ray); got != env.copper {
					t.Fatalf("after A's direct release ray = %d, want B's fallback %d", got, env.copper)
				}
			}
			if err := env.resolver.SweepProviderAccessGroups(ctx, map[string]int{}); err != nil {
				t.Fatalf("sweep: %v", err)
			}
			if state := env.mappingState(t, env.installationID); state != GroupMappingOff {
				t.Fatalf("A's mapping %s, want off", state)
			}
			if got, _ := env.groupOf(t, ray); got != env.copper {
				t.Fatalf("after A's release ray = %d, want B's fallback %d", got, env.copper)
			}
		})
	}
}

// Provider A is switched off with its release delayed, and provider B's
// placement of the shared account (sol) fails, so sol still holds A's tier.
// A's release must not count sol as released: the direct release returns the
// error and the sweep leaves A releasing, until B's placement succeeds.
// Unlinking sol at A, which nothing revisits, moves sol to A's fallback.
func TestGroupMappingReleaseKeepsAccountWhoseHandOverFailedDB(t *testing.T) {
	for _, finish := range []string{"release", "sweep", "unlink"} {
		t.Run(finish, func(t *testing.T) {
			env := newGroupAccessEnv(t, newExternalSignInEnv(t))
			ctx := t.Context()
			env.signInWith(t, "sol", membershipOf("gold"))
			atA := env.identityRow(t, env.identity("sol").Subject)
			sol := atA.UserID
			b, linkAtB := env.switchToProviderB(t)
			// Linked before B had rules, so only the hand-over places sol.
			linkAtB("sol", sol, "src-1")
			if _, err := env.pool.Exec(ctx, `INSERT INTO plugin_auth_group_mappings (plugin_installation_id, state, fallback_access_group_id, source)
				VALUES ($1, 'on', $2, 'src-1')`, b, env.copper); err != nil {
				t.Fatal(err)
			}
			fn := "test_refuse_group_write_" + env.suffix
			if _, err := env.pool.Exec(ctx, `CREATE FUNCTION `+fn+`() RETURNS trigger LANGUAGE plpgsql AS $$
				BEGIN RAISE EXCEPTION 'test: access group write refused'; END $$;
				CREATE TRIGGER `+fn+` BEFORE UPDATE ON users FOR EACH ROW
					WHEN (NEW.id = `+strconv.Itoa(sol)+` AND NEW.access_group_id = `+strconv.FormatInt(env.copper, 10)+`)
					EXECUTE FUNCTION `+fn+`()`); err != nil {
				t.Fatal(err)
			}
			dropTrigger := func() {
				_, _ = env.pool.Exec(context.WithoutCancel(ctx), `DROP TRIGGER IF EXISTS `+fn+` ON users; DROP FUNCTION IF EXISTS `+fn+`()`)
			}
			t.Cleanup(dropTrigger)

			want := env.gold
			switch finish {
			case "release":
				if err := env.resolver.ReleaseGroupMapping(ctx, env.installationID); !errors.Is(err, errHandOverPending) {
					t.Fatalf("release A = %v, want the failed hand-over", err)
				}
			case "sweep":
				counts := map[string]int{}
				if err := env.resolver.SweepProviderAccessGroups(ctx, counts); err != nil {
					t.Fatalf("sweep: %v", err)
				}
				if counts["group_sweep_failed"] == 0 {
					t.Fatalf("sweep counts %v, want the failed hand-over counted", counts)
				}
			case "unlink":
				if err := NewIdentityService(env.pool).AdminUnlink(ctx, sol, atA.ID, 0, false); err != nil {
					t.Fatalf("unlink at A: %v", err)
				}
				want = env.fallback
			}
			if state := env.mappingState(t, env.installationID); state != GroupMappingReleasing {
				t.Fatalf("A's mapping %s after the failed hand-over, want releasing", state)
			}
			var pending bool
			if err := env.pool.QueryRow(ctx, `SELECT access_group_assignment_pending FROM users WHERE id = $1`, sol).Scan(&pending); err != nil {
				t.Fatal(err)
			}
			if got, _ := env.groupOf(t, sol); got != want || !pending {
				t.Fatalf("sol in %d, pending %v; want %d and pending", got, pending, want)
			}
			// Another installation's release finishing every releasing
			// mapping must not finish A over the failed hand-over either.
			// (After an unlink sol has no identity at A, so A may finish.)
			if finish != "unlink" {
				if err := env.resolver.finishReleases(ctx, nil); err != nil {
					t.Fatalf("finish releases: %v", err)
				}
				if state := env.mappingState(t, env.installationID); state != GroupMappingReleasing {
					t.Fatalf("A's mapping %s after another release finished, want releasing", state)
				}
			}

			dropTrigger()
			if err := env.resolver.SweepProviderAccessGroups(ctx, map[string]int{}); err != nil {
				t.Fatalf("sweep: %v", err)
			}
			if state := env.mappingState(t, env.installationID); state != GroupMappingOff {
				t.Fatalf("A's mapping %s, want off", state)
			}
			if got, _ := env.groupOf(t, sol); got != env.copper {
				t.Fatalf("sol in %d, want B's fallback %d", got, env.copper)
			}
		})
	}
}

// Unlinking an identity at a provider whose rules never managed the account
// (A has no mapping) hands nothing over: B's rules, waiting for an
// administrator to confirm a new group source, leave tia's group alone.
func TestGroupMappingUnlinkAtUnmappedProviderKeepsGroupDB(t *testing.T) {
	env := newGroupAccessEnv(t, newExternalSignInEnv(t))
	ctx := t.Context()
	env.signInWith(t, "tia", membershipOf("gold"))
	atA := env.identityRow(t, env.identity("tia").Subject)
	tia := atA.UserID
	b, linkAtB := env.switchToProviderB(t)
	if _, err := env.pool.Exec(ctx, `DELETE FROM plugin_auth_group_mappings WHERE plugin_installation_id = $1`, env.installationID); err != nil {
		t.Fatal(err)
	}
	if _, err := env.pool.Exec(ctx, `INSERT INTO plugin_auth_group_mappings (plugin_installation_id, state, fallback_access_group_id, source)
		VALUES ($1, 'on', $2, 'src-1')`, b, env.copper); err != nil {
		t.Fatal(err)
	}
	linkAtB("tia", tia, "src-2")
	if got, _ := env.groupOf(t, tia); got != env.gold {
		t.Fatalf("after a source change at B tia = %d, want left in gold %d", got, env.gold)
	}
	if err := NewIdentityService(env.pool).AdminUnlink(ctx, tia, atA.ID, 0, false); err != nil {
		t.Fatalf("unlink at A: %v", err)
	}
	if got, _ := env.groupOf(t, tia); got != env.gold {
		t.Fatalf("after unlinking an unmapped identity tia = %d, want left in gold %d", got, env.gold)
	}
}
