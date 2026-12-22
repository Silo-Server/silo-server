package auth

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/manifest"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/plugins"
)

// groupMappingAdminEnv is a group access env whose plugin reports groups,
// with Ada (gold) and Bea (copper) created by the provider, and Cid, placed
// by an administrator before linking (pinned), reported in gold.
type groupMappingAdminEnv struct {
	*groupAccessEnv
	ada, bea, cid int
}

func newGroupMappingAdminEnv(t *testing.T) *groupMappingAdminEnv {
	t.Helper()
	env := &groupMappingAdminEnv{groupAccessEnv: newGroupAccessEnv(t, newExternalSignInEnv(t))}
	if _, err := env.pool.Exec(t.Context(), `INSERT INTO plugin_capabilities (plugin_installation_id, capability_type, capability_id, metadata)
		VALUES ($1, 'auth_provider.v1', 'oidc', $2)`, env.installationID, authCapabilityMetadata(t, false)); err != nil {
		t.Fatal(err)
	}
	// A plugin that doesn't report groups can't have rules.
	if _, err := env.resolver.SaveGroupMapping(t.Context(), env.installationID, env.write(1, true)); !errors.Is(err, ErrGroupMembershipUnsupported) {
		t.Fatalf("save without the capability: %v", err)
	}
	if _, err := env.pool.Exec(t.Context(), `UPDATE plugin_capabilities SET metadata = $2 WHERE plugin_installation_id = $1`,
		env.installationID, authCapabilityMetadata(t, true)); err != nil {
		t.Fatal(err)
	}
	env.signInWith(t, "ada", membershipOf("gold"))
	env.signInWith(t, "bea", membershipOf("copper"))
	env.ada = env.identityRow(t, env.identity("ada").Subject).UserID
	env.bea = env.identityRow(t, env.identity("bea").Subject).UserID
	env.cid = env.localAccount(t, "cid", "user").ID
	identity := env.identity("cid")
	identity.GroupMembership = membershipOf("gold")
	if _, err := env.resolve(t, identity, true, env.cid); err != nil {
		t.Fatalf("link: %v", err)
	}
	return env
}

// authCapabilityMetadata is the plugin_capabilities metadata an install
// stores for an auth_provider.v1 capability that declares group_membership
// as reports: the manifest's capability metadata sits under its "metadata"
// key.
func authCapabilityMetadata(t *testing.T, reports bool) map[string]any {
	t.Helper()
	records, err := plugins.CapabilityRecordsFromManifest(&pluginv1.PluginManifest{Capabilities: []*pluginv1.CapabilityDescriptor{{
		Type: "auth_provider.v1", Id: "oidc", AuthModes: []string{"oauth2"},
		Metadata: mustStruct(t, map[string]any{manifest.AuthProviderGroupMembershipKey: reports}),
	}}})
	if err != nil {
		t.Fatal(err)
	}
	return records[0].Metadata
}

func (e *groupMappingAdminEnv) write(revision int64, enabled bool, rules ...GroupMappingRule) GroupMappingInput {
	return GroupMappingInput{Revision: revision, Enabled: enabled, FallbackGroupID: e.fallback, Source: "src-1", Rules: rules}
}

func (e *groupMappingAdminEnv) wantGroup(t *testing.T, who string, userID int, want int64) {
	t.Helper()
	if got, _ := e.groupOf(t, userID); got != want {
		t.Fatalf("%s group = %d, want %d", who, got, want)
	}
}

func TestGroupMappingSaveDB(t *testing.T) {
	env := newGroupMappingAdminEnv(t)
	ctx, r := t.Context(), env.resolver

	m, err := r.GroupMapping(ctx, env.installationID)
	if err != nil {
		t.Fatal(err)
	}
	if !m.Supported || !m.ProviderActive || m.State != GroupMappingOn || len(m.Rules) != 2 || m.CurrentSource != "src-1" {
		t.Fatalf("mapping read = %+v", m)
	}
	// Ada and Bea follow the rules; Cid keeps what an administrator set.
	if m.ManagedAccounts != 2 || m.PinnedAccounts != 1 || len(m.SeenGroups) != 2 {
		t.Fatalf("counts: managed %d pinned %d seen %v", m.ManagedAccounts, m.PinnedAccounts, m.SeenGroups)
	}
	if _, err := r.SaveGroupMapping(ctx, env.installationID, env.write(m.Revision-1, true)); !errors.Is(err, ErrGroupMappingRevision) {
		t.Fatalf("save on a stale revision: %v", err)
	}
	var invalid *GroupMappingValidationError
	if _, err := r.SaveGroupMapping(ctx, env.installationID, env.write(m.Revision, true,
		GroupMappingRule{ProviderGroupID: "gold", AccessGroupID: env.gold},
		GroupMappingRule{ProviderGroupID: "gold", AccessGroupID: env.copper})); !errors.As(err, &invalid) {
		t.Fatalf("duplicate rule: %v", err)
	}

	// New rules apply at once from the recorded groups; the pin holds.
	m, err = r.SaveGroupMapping(ctx, env.installationID, env.write(m.Revision, true, GroupMappingRule{ProviderGroupID: "gold", AccessGroupID: env.copper}))
	if err != nil {
		t.Fatalf("save: %v", err)
	}
	env.wantGroup(t, "ada", env.ada, env.copper)
	env.wantGroup(t, "bea", env.bea, env.fallback)
	if got, _ := env.groupOf(t, env.cid); got == env.copper {
		t.Fatal("a pinned account followed the rules")
	}

	// A group the mapping uses can't be deleted.
	if err := access.NewGroupStore(env.pool).Delete(ctx, env.copper); !errors.Is(err, access.ErrGroupUsedBySignIn) {
		t.Fatalf("deleting a mapped group: %v", err)
	}

	// Turning the mapping off moves the accounts it placed to the fallback now.
	m, err = r.SaveGroupMapping(ctx, env.installationID, env.write(m.Revision, false))
	if err != nil || m.State != GroupMappingOff {
		t.Fatalf("turn off: %+v, %v", m, err)
	}
	env.wantGroup(t, "released ada", env.ada, env.fallback)
}

func TestGroupMappingAdoptionAndPinsDB(t *testing.T) {
	env := newGroupMappingAdminEnv(t)
	ctx, r := t.Context(), env.resolver

	// The pinned list says what the rules would give Cid before adoption.
	pinned := true
	listed, _, err := r.GroupMappingAccounts(ctx, env.installationID, 0, 50, &pinned)
	if err != nil {
		t.Fatal(err)
	}
	if len(listed) != 1 || listed[0].UserID != env.cid || listed[0].ExpectedGroup == nil || *listed[0].ExpectedGroup != env.gold {
		t.Fatalf("pinned accounts = %+v", listed)
	}
	// Adoption skips accounts already managed and applies the recorded groups.
	if n, err := r.AdoptGroupMappingAccounts(ctx, env.installationID, []int{env.cid, env.ada}); err != nil || n != 1 {
		t.Fatalf("adopt = %d, %v; want 1", n, err)
	}
	if got, pinned := env.groupOf(t, env.cid); got != env.gold || pinned {
		t.Fatalf("adopted cid: group %d pinned %v", got, pinned)
	}

	// An administrator pins Ada; the rules and the release leave her alone.
	state, err := r.SetAccessGroupPinned(ctx, env.ada, true)
	if err != nil || !state.Pinned || state.Provider == nil || state.Provider.Managed {
		t.Fatalf("pin: %+v, %v", state, err)
	}
	if _, err := env.pool.Exec(ctx, `UPDATE plugin_auth_bindings SET enabled = false WHERE plugin_installation_id = $1`, env.installationID); err != nil {
		t.Fatal(err)
	}
	if err := r.ReleaseGroupMapping(ctx, env.installationID); err != nil {
		t.Fatal(err)
	}
	env.wantGroup(t, "pinned ada", env.ada, env.gold)
	env.wantGroup(t, "released cid", env.cid, env.fallback)

	// Unpinning while the mapping is off changes nothing until it is on.
	if state, err = r.SetAccessGroupPinned(ctx, env.ada, false); err != nil || state.Pinned {
		t.Fatalf("unpin: %+v, %v", state, err)
	}
	env.wantGroup(t, "unpinned ada", env.ada, env.gold)
}

// An unpin or adoption whose rule application failed left Cid unpinned in
// the group an administrator gave her; repeating the call places her.
func TestGroupMappingRepeatFinishesApplicationDB(t *testing.T) {
	env := newGroupMappingAdminEnv(t)
	ctx, r := t.Context(), env.resolver
	leaveUnplaced := func() {
		t.Helper()
		if _, err := env.pool.Exec(ctx, `UPDATE users SET access_group_pinned = false, access_group_id = $2 WHERE id = $1`, env.cid, env.copper); err != nil {
			t.Fatal(err)
		}
	}

	leaveUnplaced()
	if _, err := r.SetAccessGroupPinned(ctx, env.cid, false); err != nil {
		t.Fatalf("repeat unpin: %v", err)
	}
	env.wantGroup(t, "cid after repeated unpin", env.cid, env.gold)

	leaveUnplaced()
	if n, err := r.AdoptGroupMappingAccounts(ctx, env.installationID, []int{env.cid}); err != nil || n != 0 {
		t.Fatalf("repeat adopt = %d, %v; want 0 newly unpinned", n, err)
	}
	env.wantGroup(t, "cid after repeated adoption", env.cid, env.gold)
}

// Saving rules that are on, adopting an account, and unpinning one commit
// the re-check request with the change: when the request is refused, the
// change fails with that error and neither it nor the request is stored.
func TestGroupMappingRecheckRequestCommitsWithTheChangeDB(t *testing.T) {
	env := newGroupMappingAdminEnv(t)
	ctx, r := t.Context(), env.resolver
	rules := []GroupMappingRule{{ProviderGroupID: "gold", AccessGroupID: env.gold}}
	// refused runs change while writing the re-check request for userID
	// fails, requires the change to fail with that refusal, and requires the
	// request not to be stored.
	refused := func(label string, userID int, change func() error) {
		t.Helper()
		if _, err := env.pool.Exec(ctx, `UPDATE plugin_auth_identities SET last_checked_at = NOW() WHERE plugin_installation_id = $1`, env.installationID); err != nil {
			t.Fatal(err)
		}
		fn := "test_refuse_recheck_request_" + env.suffix
		if _, err := env.pool.Exec(ctx, `CREATE FUNCTION `+fn+`() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN RAISE EXCEPTION 'test: re-check request refused'; END $$;
			CREATE TRIGGER `+fn+` BEFORE UPDATE ON plugin_auth_identities FOR EACH ROW
				WHEN (OLD.user_id = `+strconv.Itoa(userID)+` AND OLD.last_checked_at IS NOT NULL AND NEW.last_checked_at IS NULL)
				EXECUTE FUNCTION `+fn+`()`); err != nil {
			t.Fatal(err)
		}
		drop := func() {
			_, _ = env.pool.Exec(context.WithoutCancel(ctx), `DROP TRIGGER IF EXISTS `+fn+` ON plugin_auth_identities; DROP FUNCTION IF EXISTS `+fn+`()`)
		}
		t.Cleanup(drop)
		changeErr := change()
		drop()
		if changeErr == nil || !strings.Contains(changeErr.Error(), "test: re-check request refused") {
			t.Fatalf("%s: err %v, want the refused re-check request", label, changeErr)
		}
		var requested bool
		if err := env.pool.QueryRow(ctx, `SELECT last_checked_at IS NULL FROM plugin_auth_identities WHERE user_id = $1 AND plugin_installation_id = $2`,
			userID, env.installationID).Scan(&requested); err != nil {
			t.Fatal(err)
		}
		if requested {
			t.Fatalf("%s: the re-check request was stored without the change", label)
		}
	}

	before, err := r.GroupMapping(ctx, env.installationID)
	if err != nil {
		t.Fatal(err)
	}
	refused("save", env.ada, func() error {
		_, err := r.SaveGroupMapping(ctx, env.installationID, env.write(before.Revision, true, rules...))
		return err
	})
	after, err := r.GroupMapping(ctx, env.installationID)
	if err != nil {
		t.Fatal(err)
	}
	if after.Revision != before.Revision || len(after.Rules) != len(before.Rules) {
		t.Fatalf("save: the mapping changed without its re-check request: revision %d -> %d, %d rules -> %d",
			before.Revision, after.Revision, len(before.Rules), len(after.Rules))
	}

	for _, tc := range []struct {
		name   string
		change func() error
	}{
		{"unpin", func() error { _, err := r.SetAccessGroupPinned(ctx, env.cid, false); return err }},
		{"adopt", func() error {
			_, err := r.AdoptGroupMappingAccounts(ctx, env.installationID, []int{env.cid})
			return err
		}},
	} {
		refused(tc.name, env.cid, tc.change)
		if _, pinned := env.groupOf(t, env.cid); !pinned {
			t.Fatalf("%s: cid was unpinned without the re-check request", tc.name)
		}
	}
}

// Saving rules that are on, adopting an account, and unpinning one commit
// before the rules are applied from the recorded membership. If the process
// stops in between, the sweep must place the account: its membership is
// fresh, so the sweep wouldn't age it out, and an account that can also sign
// in with a password, whose provider answered UNSUPPORTED, isn't re-checked.
// Here another transaction's key-share lock on the account row holds the
// placement off. Interrupt the call once PostgreSQL sees it waiting.
func TestGroupMappingChangeInterruptedBeforePlacementDB(t *testing.T) {
	for _, tc := range []struct {
		name string
		// change hands the account to the rules, which put it in want.
		change func(ctx context.Context, env *groupMappingAdminEnv, revision int64) (userID int, want int64, err error)
	}{
		{"save", func(ctx context.Context, env *groupMappingAdminEnv, revision int64) (int, int64, error) {
			_, err := env.resolver.SaveGroupMapping(ctx, env.installationID, env.write(revision, true,
				GroupMappingRule{ProviderGroupID: "gold", AccessGroupID: env.copper}))
			return env.ada, env.copper, err
		}},
		{"unpin", func(ctx context.Context, env *groupMappingAdminEnv, _ int64) (int, int64, error) {
			_, err := env.resolver.SetAccessGroupPinned(ctx, env.cid, false)
			return env.cid, env.gold, err
		}},
		{"adopt", func(ctx context.Context, env *groupMappingAdminEnv, _ int64) (int, int64, error) {
			_, err := env.resolver.AdoptGroupMappingAccounts(ctx, env.installationID, []int{env.cid})
			return env.cid, env.gold, err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newGroupMappingAdminEnv(t)
			ctx := t.Context()
			if _, err := env.pool.Exec(ctx, `UPDATE users SET access_group_id = $2 WHERE id = $1`, env.cid, env.copper); err != nil {
				t.Fatal(err)
			}
			m, err := env.resolver.GroupMapping(ctx, env.installationID)
			if err != nil {
				t.Fatal(err)
			}
			blocker, err := env.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = blocker.Rollback(context.WithoutCancel(ctx)) }()
			// The user id isn't known before the change runs, so hold both.
			if _, err := blocker.Exec(ctx, `SELECT 1 FROM users WHERE id = ANY($1) FOR KEY SHARE`, []int{env.ada, env.cid}); err != nil {
				t.Fatal(err)
			}
			callCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			var userID int
			var want int64
			var changeErr error
			done := make(chan struct{})
			go func() {
				defer close(done)
				userID, want, changeErr = tc.change(callCtx, env, m.Revision)
			}()
			// On failure, let the deferred rollback release the row before joining.
			t.Cleanup(func() { <-done })
			env.waitBlockedBy(t, blocker, "%", "the placement never blocked on the account row")
			cancel()
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("the blocked placement did not stop on cancellation")
			}
			if err := blocker.Rollback(ctx); err != nil {
				t.Fatal(err)
			}
			if changeErr == nil {
				t.Fatal("the placement after the commit ran; the test no longer interrupts it")
			}
			before, pinned := env.groupOf(t, userID)
			if pinned || before == want {
				t.Fatalf("after the interrupted %s: group %d pinned %v; want the change committed and the account not yet placed (%v)",
					tc.name, before, pinned, changeErr)
			}

			if err := env.resolver.SweepProviderAccessGroups(ctx, map[string]int{}); err != nil {
				t.Fatal(err)
			}
			env.wantGroup(t, "account after the sweep", userID, want)
			if state, err := env.resolver.AccountGroupManagement(ctx, userID); err != nil || state.Pending {
				t.Fatalf("after the sweep: %+v, %v; want nothing pending", state, err)
			}
		})
	}
}

// Saving rules that move Ada and Bea, when Ada's group write fails: the save
// succeeds (the rules are stored), Bea is still placed, Ada stays pending,
// and the sweep counts Ada's failed placement until the write succeeds.
func TestGroupMappingSaveFailedPlacementStaysVisibleDB(t *testing.T) {
	env := newGroupMappingAdminEnv(t)
	ctx, r := t.Context(), env.resolver
	fn := "test_refuse_group_write_" + env.suffix
	if _, err := env.pool.Exec(ctx, `CREATE FUNCTION `+fn+`() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN RAISE EXCEPTION 'test: access group write refused'; END $$;
		CREATE TRIGGER `+fn+` BEFORE UPDATE ON users FOR EACH ROW
			WHEN (NEW.id = `+strconv.Itoa(env.ada)+` AND NEW.access_group_id = `+strconv.FormatInt(env.copper, 10)+`)
			EXECUTE FUNCTION `+fn+`()`); err != nil {
		t.Fatal(err)
	}
	dropTrigger := func() {
		_, _ = env.pool.Exec(context.WithoutCancel(ctx), `DROP TRIGGER IF EXISTS `+fn+` ON users; DROP FUNCTION IF EXISTS `+fn+`()`)
	}
	t.Cleanup(dropTrigger)

	m, err := r.GroupMapping(ctx, env.installationID)
	if err != nil {
		t.Fatal(err)
	}
	m, err = r.SaveGroupMapping(ctx, env.installationID, env.write(m.Revision, true, GroupMappingRule{ProviderGroupID: "gold", AccessGroupID: env.copper}))
	if err != nil || len(m.Rules) != 1 {
		t.Fatalf("save = %+v, %v; want the rules saved", m, err)
	}
	env.wantGroup(t, "bea", env.bea, env.fallback)
	env.wantGroup(t, "ada", env.ada, env.gold)
	if state, err := r.AccountGroupManagement(ctx, env.ada); err != nil || !state.Pending {
		t.Fatalf("ada after the failed placement: %+v, %v; want pending", state, err)
	}

	counts := map[string]int{}
	if err := r.SweepProviderAccessGroups(ctx, counts); err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if counts["group_sweep_failed"] != 1 {
		t.Fatalf("sweep counts %v, want ada's failed placement counted", counts)
	}

	dropTrigger()
	counts = map[string]int{}
	if err := r.SweepProviderAccessGroups(ctx, counts); err != nil {
		t.Fatalf("sweep: %v", err)
	}
	env.wantGroup(t, "ada after the sweep", env.ada, env.copper)
	if counts["group_sweep_failed"] != 0 {
		t.Fatalf("sweep counts %v, want no failure", counts)
	}
}

// Provider A was turned off by a path that didn't release it, so its rules
// are still on, and provider B, whose rules are on, now places Ada. A
// answered for Ada more recently than B did. The Access tab reports B, whose
// rules assign Ada's group.
func TestAccountGroupManagementReportsAssigningProviderDB(t *testing.T) {
	env := newGroupMappingAdminEnv(t)
	ctx := t.Context()
	b, linkAtB := env.switchToProviderB(t)
	if _, err := env.pool.Exec(ctx, `UPDATE plugin_auth_group_mappings SET state = 'on' WHERE plugin_installation_id = $1`, env.installationID); err != nil {
		t.Fatal(err)
	}
	if _, err := env.pool.Exec(ctx, `INSERT INTO plugin_auth_group_mappings (plugin_installation_id, state, fallback_access_group_id, source)
		VALUES ($1, 'on', $2, 'src-1')`, b, env.copper); err != nil {
		t.Fatal(err)
	}
	linkAtB("ada", env.ada, "src-1")
	if _, err := env.pool.Exec(ctx, `UPDATE plugin_auth_identities SET group_membership_seen_at = NOW() + interval '1 minute'
		WHERE plugin_installation_id = $1 AND user_id = $2`, env.installationID, env.ada); err != nil {
		t.Fatal(err)
	}
	state, err := env.resolver.AccountGroupManagement(ctx, env.ada)
	if err != nil {
		t.Fatal(err)
	}
	if state.Provider == nil || state.Provider.InstallationID != b || !state.Provider.Managed {
		t.Fatalf("access tab provider = %+v, want B (%d) managing ada", state.Provider, b)
	}
}
