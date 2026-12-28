package backup

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// TestProfileLimitsReadAFollowedGroupsChannelsDB pins that the restore's
// check of a profile's TV grant reads the channels a granted collection
// holds as access decides them: a collection that follows a source group
// holds that group's switched-on channels, which a restore that brings the
// grant back hands the profile, so they count as its channels.
func TestProfileLimitsReadAFollowedGroupsChannelsDB(t *testing.T) {
	pool, _ := testDB(t)
	ctx := t.Context()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	suffix := randomHex(t, 4)
	id := func(name string) string { return name + "-" + suffix }
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := tx.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	var user int
	if err := tx.QueryRow(ctx, `INSERT INTO users (role, username) VALUES ('user', $1) RETURNING id`, id("grant")).Scan(&user); err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO user_profiles (id, user_id, name, is_primary, is_child) VALUES ($1, $2, 'Child', false, true)`, id("child"), user)
	exec(`INSERT INTO tv_sources (id, kind, name, enabled, config_ciphertext, config_generation, device_id)
		VALUES ($1, 'tuner', $1, true, 'c', 1, $1)`, id("src"))
	for name, enabled := range map[string]bool{"on": true, "off": false, "stored": true} {
		exec(`INSERT INTO tv_channels (id, source_id, source_channel_id, name, enabled, source_group) VALUES ($1, $2, $1, $1, $3, $4)`,
			id(name), id("src"), enabled, id("group"))
	}
	exec(`INSERT INTO tv_collections (id, name, channel_order) VALUES ($1, $1, 'number')`, id("following"))
	exec(`INSERT INTO tv_collection_groups (collection_id, source_id, source_group, position) VALUES ($1, $2, $3, 0)`,
		id("following"), id("src"), id("group"))
	exec(`INSERT INTO tv_collections (id, name) VALUES ($1, $1)`, id("ordinary"))
	exec(`INSERT INTO tv_collection_channels (collection_id, channel_id, position) VALUES ($1, $2, 0)`, id("ordinary"), id("stored"))
	for _, collection := range []string{"following", "ordinary"} {
		exec(`INSERT INTO tv_access_allowances (user_id, profile_id, target, collection_id) VALUES ($1, $2, 'collection', $3)`, user, id("child"), id(collection))
	}

	accounts, err := readAuthority(ctx, tx, []int{user})
	if err != nil {
		t.Fatal(err)
	}
	got := accounts[user].profiles[id("child")].tvChannels
	if want := slices.Sorted(slices.Values([]string{id("on"), id("stored")})); !slices.Equal(got, want) {
		t.Errorf("the child's granted channels read %v, want %v: the followed group's switched-on one and the stored one", got, want)
	}
}

// checkRestoredAllowances: a full restore brings the Live TV allowances
// back, and the restore's authority check reads them as the projection
// does: the profile's own collection as its grant, and its reach as the
// account's and its own allowances in restricted mode.
func checkRestoredAllowances(t *testing.T, restored *pgxpool.Pool, seed roundTripSeed) {
	t.Helper()
	ctx := t.Context()
	var rows int
	if err := restored.QueryRow(ctx, `SELECT count(*) FROM tv_access_allowances WHERE user_id = $1`, seed.userID).Scan(&rows); err != nil || rows != 2 {
		t.Fatalf("restored allowances: %d, %v; want 2", rows, err)
	}
	tx, err := restored.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	accounts, err := readAuthority(ctx, tx, []int{int(seed.userID)})
	if err != nil {
		t.Fatal(err)
	}
	got := accounts[int(seed.userID)].profiles[seed.profileID]
	var want []string
	for _, collection := range seed.collections {
		key, _ := json.Marshal([]any{"collection", nil, nil, collection})
		want = append(want, string(key))
	}
	slices.Sort(want)
	if !slices.Equal(got.tvCollections, []string{seed.collections[1]}) || !slices.Equal(reachKeys(t, got.tvReach), want) {
		t.Errorf("restored authority: grants %v, reach %v; want [%s] and %v", got.tvCollections, got.tvReach, seed.collections[1], want)
	}
}

// TestProfileLimitsReadLiveTVReachDB: the restore's authority check reads a
// profile's Live TV reach as the projection decides it: every channel in
// everyone mode and for an administrator, and in restricted mode the
// targets of its access group's, its account's and its own allowances,
// with each channel they reach now. A channel a target no longer reaches
// on the live server (taken out of a collection or a group, turned off,
// its source turned off) is one the restored reach has and the live one
// lacks, so the restore is wider.
func TestProfileLimitsReadLiveTVReachDB(t *testing.T) {
	pool, _ := testDB(t)
	ctx := t.Context()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// Rolled back: the mode written below is never seen by another test.
	defer func() { _ = tx.Rollback(ctx) }()
	suffix := randomHex(t, 4)
	id := func(name string) string { return name + "-" + suffix }
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := tx.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	var group int64
	if err := tx.QueryRow(ctx, `INSERT INTO access_groups (name) VALUES ($1) RETURNING id`, id("group")).Scan(&group); err != nil {
		t.Fatal(err)
	}
	var user, admin int
	if err := tx.QueryRow(ctx, `INSERT INTO users (role, username, access_group_id) VALUES ('user', $1, $2) RETURNING id`, id("viewer"), group).Scan(&user); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO users (role, username) VALUES ('admin', $1) RETURNING id`, id("admin")).Scan(&admin); err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO user_profiles (id, user_id, name) VALUES ($1, $2, 'Adult'), ($3, $2, 'Other')`, id("adult"), user, id("other"))
	exec(`INSERT INTO user_profiles (id, user_id, name) VALUES ($1, $2, 'Boss')`, id("boss"), admin)
	// The group is allowed one source, the account one group of another,
	// the adult profile a collection of a channel of a third.
	for _, src := range []string{"src", "src2", "src3"} {
		exec(`INSERT INTO tv_sources (id, kind, name, enabled, config_ciphertext, config_generation, device_id)
			VALUES ($1, 'tuner', $1, true, 'c', 1, $1)`, id(src))
	}
	channel := func(name, src, group string) {
		exec(`INSERT INTO tv_channels (id, source_id, source_channel_id, name, enabled, source_group) VALUES ($1, $2, $1, $1, true, $3)`, id(name), id(src), group)
	}
	channel("held", "src", "")
	channel("news", "src2", "News")
	channel("sport", "src2", "Sport")
	channel("kept", "src3", "")
	exec(`INSERT INTO tv_collections (id, name) VALUES ($1, $1)`, id("col"))
	exec(`INSERT INTO tv_collection_channels (collection_id, channel_id, position) VALUES ($1, $2, 0)`, id("col"), id("kept"))
	exec(`INSERT INTO tv_access_allowances (access_group_id, target, source_id) VALUES ($1, 'source', $2)`, group, id("src"))
	exec(`INSERT INTO tv_access_allowances (user_id, target, source_id, source_group) VALUES ($1, 'source_group', $2, 'News')`, user, id("src2"))
	exec(`INSERT INTO tv_access_allowances (user_id, profile_id, target, collection_id) VALUES ($1, $2, 'collection', $3)`, user, id("adult"), id("col"))
	key := func(target string, source, group, collection any) string {
		data, _ := json.Marshal([]any{target, source, group, collection})
		return string(data)
	}
	read := func(userID int, profile string) tvReach {
		t.Helper()
		accounts, err := readAuthority(ctx, tx, []int{userID})
		if err != nil {
			t.Fatal(err)
		}
		return accounts[userID].profiles[profile].tvReach
	}
	if got := read(user, id("adult")); !slices.Equal(got.targets, []string{tvReachAll}) {
		t.Errorf("everyone mode: reach %v, want everything", got)
	}
	exec(`INSERT INTO server_settings (key, value) VALUES ('tv.access_mode', 'restricted') ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value`)
	adult := slices.Sorted(slices.Values([]string{key("source", id("src"), nil, nil), key("source_group", id("src2"), "News", nil),
		key("collection", nil, nil, id("col")), "channel:" + id("held"), "channel:" + id("news"), "channel:" + id("kept")}))
	restored := read(user, id("adult"))
	if got := reachKeys(t, restored); !slices.Equal(got, adult) {
		t.Errorf("restricted: the adult's reach %v, want %v", got, adult)
	}
	// Each change on the live server after the backup, undone before the
	// next: restoring the backup would hand the channel back.
	for _, change := range []struct{ name, channel, do, undo string }{
		{"a channel taken out of the collection", id("kept"), `DELETE FROM tv_collection_channels WHERE channel_id = $1`,
			`INSERT INTO tv_collection_channels (collection_id, channel_id, position) VALUES ('` + id("col") + `', $1, 0)`},
		{"a channel moved out of the allowed group", id("news"), `UPDATE tv_channels SET source_group = 'Other' WHERE id = $1`,
			`UPDATE tv_channels SET source_group = 'News' WHERE id = $1`},
		{"a channel of the allowed source turned off", id("held"), `UPDATE tv_channels SET enabled = false WHERE id = $1`,
			`UPDATE tv_channels SET enabled = true WHERE id = $1`},
		{"a channel no longer listed", id("held"), `UPDATE tv_channels SET present = false WHERE id = $1`,
			`UPDATE tv_channels SET present = true WHERE id = $1`},
		{"the group's source turned off", id("news"), `UPDATE tv_sources SET enabled = false WHERE id = (SELECT source_id FROM tv_channels WHERE id = $1)`,
			`UPDATE tv_sources SET enabled = true WHERE id = (SELECT source_id FROM tv_channels WHERE id = $1)`},
	} {
		exec(change.do, change.channel)
		if live := read(user, id("adult")); !restored.widerThan(live) {
			t.Errorf("%s: restored %v is not wider than live %v", change.name, restored, live)
		}
		exec(change.undo, change.channel)
	}
	if live := read(user, id("adult")); restored.widerThan(live) {
		t.Errorf("unchanged: restored %v is wider than live %v", restored, live)
	}
	if got := reachKeys(t, read(user, id("other"))); !slices.Equal(got, slices.Sorted(slices.Values([]string{key("source", id("src"), nil, nil),
		key("source_group", id("src2"), "News", nil), "channel:" + id("held"), "channel:" + id("news")}))) {
		t.Errorf("restricted: the other profile's reach %v, want its group's and its account's", got)
	}
	if got := read(admin, id("boss")); !slices.Equal(got.targets, []string{tvReachAll}) {
		t.Errorf("an administrator's reach %v, want everything", got)
	}
}

// TestInviteePolicyCountsLiveTVReachDB: an invitation, an invite code or an
// auto-provisioning binding carried through a restore must not mint
// accounts with Live TV the live server would not give them. The account
// one would create reaches what its access group is allowed in restricted
// mode and everything in everyone mode, so a backup that allowed the group
// more, or was in everyone mode, is wider.
func TestInviteePolicyCountsLiveTVReachDB(t *testing.T) {
	pool, _ := testDB(t)
	ctx := t.Context()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// Rolled back: the mode and allowances written below are never seen by
	// another test.
	defer func() { _ = tx.Rollback(ctx) }()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := tx.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	suffix := randomHex(t, 4)
	var group, defaultGroup int64
	if err := tx.QueryRow(ctx, `INSERT INTO access_groups (name) VALUES ($1) RETURNING id`, "invited-"+suffix).Scan(&group); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `SELECT id FROM access_groups WHERE is_default`).Scan(&defaultGroup); err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO tv_sources (id, kind, name, enabled, config_ciphertext, config_generation, device_id)
		VALUES ($1, 'tuner', $1, true, 'c', 1, $1)`, "src-"+suffix)
	exec(`INSERT INTO tv_channels (id, source_id, source_channel_id, name, enabled) VALUES ($1, $2, $1, $1, true)`, "ch-"+suffix, "src-"+suffix)
	setMode := func(mode string) {
		exec(`INSERT INTO server_settings (key, value) VALUES ('tv.access_mode', $1) ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value`, mode)
	}
	grants := map[string]inviteeGrant{
		"an invitation to a group":           {role: models.RoleUser, groupID: &group},
		"an invite code (the default group)": {role: models.RoleUser},
		"an administrator's invitation":      {role: models.RoleAdmin},
	}
	policies := func() map[string]grantPolicy {
		t.Helper()
		out := map[string]grantPolicy{}
		for name, g := range grants {
			p, err := inviteePolicy(ctx, tx, g)
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			out[name] = p
		}
		return out
	}
	// The live server: restricted, nothing allowed to either group.
	setMode("restricted")
	exec(`DELETE FROM tv_access_allowances WHERE access_group_id = $1`, defaultGroup)
	live := policies()
	for _, backup := range []struct {
		name  string
		state func()
		wider map[string]bool
	}{
		{"the same", func() {}, nil},
		{"every channel allowed to both groups", func() {
			exec(`INSERT INTO tv_access_allowances (access_group_id, target) VALUES ($1, 'all'), ($2, 'all')`, group, defaultGroup)
		}, map[string]bool{"an invitation to a group": true, "an invite code (the default group)": true}},
		{"the source allowed to the invited group", func() {
			exec(`INSERT INTO tv_access_allowances (access_group_id, target, source_id) VALUES ($1, 'source', $2)`, group, "src-"+suffix)
		}, map[string]bool{"an invitation to a group": true}},
		{"everyone mode", func() { setMode("everyone") }, map[string]bool{"an invitation to a group": true, "an invite code (the default group)": true}},
	} {
		backup.state()
		for name, restored := range policies() {
			if got := restored.widerThan(live[name]); got != backup.wider[name] {
				t.Errorf("backup %s, %s: wider %v, want %v", backup.name, name, got, backup.wider[name])
			}
		}
		setMode("restricted")
		exec(`DELETE FROM tv_access_allowances WHERE access_group_id = ANY($1)`, []int64{group, defaultGroup})
	}
}

// reachKeys lists what a reach holds, sorted: its targets' keys as compact
// JSON, which the database renders with spaces, and each channel they reach as
// "channel:" and its id.
func reachKeys(t *testing.T, reach tvReach) []string {
	t.Helper()
	var out []string
	for _, key := range reach.targets {
		for _, channel := range reach.channels[key] {
			out = append(out, "channel:"+channel)
		}
		var v []any
		if err := json.Unmarshal([]byte(key), &v); err != nil {
			t.Fatalf("reach key %q: %v", key, err)
		}
		data, _ := json.Marshal(v)
		out = append(out, string(data))
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// TestNewAccountJoinsAGroupOnlyWithinItsLiveTVReachDB: a new account joins
// the access group of its name only if the group's Live TV allowances here
// reach no more than the account did in the backup, through its group and
// itself; in everyone mode on both sides nothing changes from before
// allowances.
func TestNewAccountJoinsAGroupOnlyWithinItsLiveTVReachDB(t *testing.T) {
	f := newSelectiveFixture(t)
	ctx := t.Context()
	sfx := randomHex(t, 4)
	t.Cleanup(func() {
		_, _ = f.pool.Exec(context.Background(), `DELETE FROM users WHERE username::text LIKE $1`, "%-"+sfx)
	})
	group := testGroup(t, f.pool, "tvreach-"+sfx, 0)
	source := "tvreach-src-" + sfx
	dbExec(t, f.pool, `INSERT INTO tv_sources (id, kind, name, enabled) VALUES ($1, 'tuner', $1, true)`, source)
	t.Cleanup(func() { _, _ = f.pool.Exec(context.Background(), `DELETE FROM tv_sources WHERE id = $1`, source) })
	setMode := func(mode tv.AccessMode) {
		t.Helper()
		if err := f.settings.Set(ctx, tv.SettingAccessMode, string(mode)); err != nil {
			t.Fatal(err)
		}
	}
	// Large groups exercise both the string bound and the account size limit.
	// Escaping '<' in JSON would put even one subject's targets over 1 MiB.
	allowGroup := func(what string) {
		t.Helper()
		dbExec(t, f.pool, `DELETE FROM tv_access_allowances WHERE access_group_id = $1`, group)
		switch what {
		case "all":
			dbExec(t, f.pool, `INSERT INTO tv_access_allowances (access_group_id, target) VALUES ($1, 'all')`, group)
		case "source":
			dbExec(t, f.pool, `INSERT INTO tv_access_allowances (access_group_id, target, source_id) VALUES ($1, 'source', $2)`, group, source)
		case "groups-a", "groups-b":
			dbExec(t, f.pool, `INSERT INTO tv_access_allowances (access_group_id, target, source_id, source_group)
				SELECT $1, 'source_group', $2, lpad(n::text, $3, '<') || right($4::text, 1)
				FROM generate_series(1, $5::int) n`, group, source, tv.MaxAllowanceGroupBytes-1, what, tv.MaxAllowances)
		}
	}
	for i, c := range []struct {
		name         string
		mode         tv.AccessMode
		backup, here string
		sameServer   bool
		widened      bool
	}{
		{"restricted, the group allowed after the backup", tv.AccessRestricted, "", "all", false, true},
		{"restricted, the group allowed then and now", tv.AccessRestricted, "all", "all", false, false},
		{"restricted, the group allowed nothing then and now", tv.AccessRestricted, "", "", false, false},
		{"restricted, the same source then and now, on this server", tv.AccessRestricted, "source", "source", true, false},
		{"restricted, a source in another server's backup", tv.AccessRestricted, "source", "source", false, true},
		{"restricted, maximum group labels round trip", tv.AccessRestricted, "groups-a", "groups-a", true, false},
		{"restricted, the last byte of each group changed", tv.AccessRestricted, "groups-a", "groups-b", true, true},
		{"everyone, as before allowances", tv.AccessEveryone, "", "all", false, false},
	} {
		name := fmt.Sprintf("tvreach%d-%s", i, sfx)
		account := testAccount(t, f.pool, name, fakeHash("hash-"+name), &group, nil)
		testProfile(t, f.pool, account, name+"-main", "Main", true, "")
		setMode(c.mode)
		allowGroup(c.backup)
		if c.backup == "groups-a" {
			// A full account and a full group can contribute 400 distinct targets.
			dbExec(t, f.pool, `INSERT INTO tv_access_allowances (user_id, target, source_id, source_group)
				SELECT $1, 'source_group', $2, lpad(n::text, $3, '<') || 'c'
				FROM generate_series(1, $4::int) n`, account, source, tv.MaxAllowanceGroupBytes-1, tv.MaxAllowances)
		}
		backup, err := backupUnderLock(t, f.svc, KindManual)
		if err != nil {
			t.Fatal(err)
		}
		dbExec(t, f.pool, `DELETE FROM users WHERE id = $1`, account)
		allowGroup(c.here)
		if !c.sameServer {
			f.moveToAnotherServer(t, backup.ID)
		}
		preview, err := f.svc.Preview(ctx, backup.ID, false)
		if err != nil {
			t.Fatal(err)
		}
		id := strconv.Itoa(account)
		item := previewItem(t, preview, SectionUsers, id)
		differs := item.Account != nil && slices.ContainsFunc(item.Account.PolicyDifferences, func(d PolicyDifference) bool { return d.Field == "live_tv_access" })
		if differs != c.widened || item.Selectable == c.widened {
			t.Errorf("%s: preview selectable %v, differences %+v; want Live TV wider %v", c.name, item.Selectable, item.Account, c.widened)
		}
		main := ProfileSelection{Profile: name + "-main", Target: TargetNew, DataTypes: []string{}}
		report := f.restoreUsers(t, backup.ID, preview.Digest, []UserSelection{{Account: id, Target: TargetNew, Profiles: []ProfileSelection{main}}})
		got := reportItem(t, report, SectionUsers, id)
		if c.widened && (got.Outcome != OutcomeLeftOut || got.Reason != ReasonPolicyWider) {
			t.Errorf("%s: restore = %+v, want left out as wider", c.name, got)
		}
		if !c.widened && got.Outcome != OutcomeRestored {
			t.Errorf("%s: restore = %+v, want restored", c.name, got)
		}
		if n := countRows(t, f.pool, `SELECT count(*) FROM users WHERE username::text = $1`, name); (n == 1) == c.widened {
			t.Errorf("%s: %d accounts named %s after the restore", c.name, n, name)
		}
	}
}
