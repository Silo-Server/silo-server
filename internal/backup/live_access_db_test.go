package backup

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/tv"
	"github.com/Silo-Server/silo-server/internal/tv/liveaccess"
)

// accessTx is a transaction that an access test writes to and rolls back.
type accessTx struct {
	t      *testing.T
	tx     pgx.Tx
	suffix string
}

func newAccessTx(t *testing.T) accessTx {
	t.Helper()
	pool, _ := testDB(t)
	tx, err := pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	return accessTx{t: t, tx: tx, suffix: randomHex(t, 4)}
}

func (db accessTx) id(name string) string { return name + "-" + db.suffix }

func (db accessTx) exec(sql string, args ...any) {
	db.t.Helper()
	if _, err := db.tx.Exec(db.t.Context(), sql, args...); err != nil {
		db.t.Fatal(err)
	}
}

// insert runs an INSERT that returns the id of its row.
func (db accessTx) insert(sql string, args ...any) int64 {
	db.t.Helper()
	var id int64
	if err := db.tx.QueryRow(db.t.Context(), sql, args...).Scan(&id); err != nil {
		db.t.Fatal(err)
	}
	return id
}

func (db accessTx) reach(userID int64, profile string) tvReach {
	db.t.Helper()
	accounts, err := readAuthority(db.t.Context(), db.tx, []int{int(userID)})
	if err != nil {
		db.t.Fatal(err)
	}
	return accounts[int(userID)].profiles[profile].tvReach
}

func (db accessTx) source(name string) {
	db.t.Helper()
	db.exec(`INSERT INTO tv_sources (id, kind, name, enabled, config_ciphertext, config_generation, device_id) VALUES ($1, 'tuner', $1, true, 'c', 1, $1)`, db.id(name))
}

func (db accessTx) channel(name, source, group string) {
	db.t.Helper()
	db.exec(`INSERT INTO tv_channels (id, source_id, source_channel_id, name, enabled, source_group, content_rating) VALUES ($1, $2, $1, $1, true, $3, 'TV-PG')`,
		db.id(name), db.id(source), group)
}

// beforeSettings makes the database look as one from before live access
// settings does.
func (db accessTx) beforeSettings() {
	db.t.Helper()
	db.exec(`ALTER TABLE tv_access_allowances_before_settings RENAME TO tv_access_allowances`)
	db.exec(`ALTER TABLE tv_profile_collection_grants_before_settings RENAME TO tv_profile_collection_grants`)
	db.exec(`DELETE FROM tv_access_allowances`)
	db.exec(`DELETE FROM tv_profile_collection_grants`)
	db.exec(`INSERT INTO server_settings (key, value) VALUES ('tv.access_mode', 'restricted') ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value`)
}

// liveHousehold is an account whose group has a source, with an adult, and a
// child that was also given a collection: one that follows a playlist group.
type liveHousehold struct {
	accessTx
	group, user, admin int64
}

func newLiveHousehold(t *testing.T) liveHousehold {
	t.Helper()
	h := liveHousehold{accessTx: newAccessTx(t)}
	h.group = h.insert(`INSERT INTO access_groups (name, live_access) VALUES ($1, 'chosen') RETURNING id`, h.id("group"))
	h.user = h.insert(`INSERT INTO users (role, username, access_group_id) VALUES ('user', $1, $2) RETURNING id`, h.id("viewer"), h.group)
	h.admin = h.insert(`INSERT INTO users (role, username) VALUES ('admin', $1) RETURNING id`, h.id("admin"))
	h.exec(`INSERT INTO user_profiles (id, user_id, name, is_child, max_content_rating) VALUES ($1, $3, 'Adult', false, ''), ($2, $3, 'Child', true, 'TV-PG')`, h.id("adult"), h.id("child"), h.user)
	h.exec(`INSERT INTO user_profiles (id, user_id, name) VALUES ($1, $2, 'Boss')`, h.id("boss"), h.admin)
	h.source("src")
	h.source("src2")
	h.channel("held", "src", "")
	h.channel("news", "src2", "News")
	h.channel("cartoons", "src", "Kids")
	h.channel("drawing", "src", "Kids")
	h.exec(`INSERT INTO tv_collections (id, name, channel_order) VALUES ($1, $1, 'number')`, h.id("col"))
	h.exec(`INSERT INTO tv_collection_groups (collection_id, source_id, source_group, position) VALUES ($1, $2, 'Kids', 0)`, h.id("col"), h.id("src"))
	return h
}

// settings gives the household its access in a database that has settings.
func (h liveHousehold) settings() {
	h.t.Helper()
	h.exec(`INSERT INTO tv_access_targets (access_group_id, target, source_id) VALUES ($1, 'source', $2)`, h.group, h.id("src"))
	h.exec(`INSERT INTO tv_access_targets (user_id, profile_id, target, collection_id, strict) VALUES ($1, $2, 'collection', $3, true)`, h.user, h.id("child"), h.id("col"))
	h.exec(`INSERT INTO tv_collection_allowed (collection_id, channel_id, source_group) VALUES ($1, $2, 'Kids'), ($1, $3, 'Kids')`, h.id("col"), h.id("cartoons"), h.id("drawing"))
}

// TestProfileLimitsReadLiveAccessDB: the restore's authority check reads what a
// profile has of Live as viewing decides it. Whatever was taken from a profile
// since the backup, a target or one channel of it, is what the backup has and
// this server lacks, so the restore is wider.
func TestProfileLimitsReadLiveAccessDB(t *testing.T) {
	h := newLiveHousehold(t)
	h.settings()
	sorted := func(names ...string) []string {
		for i, name := range names {
			names[i] = h.id(name)
		}
		slices.Sort(names)
		return names
	}
	adult, child := h.reach(h.user, h.id("adult")), h.reach(h.user, h.id("child"))
	if want := sorted("held", "cartoons", "drawing"); !slices.Equal(slices.Sorted(slices.Values(adult.channels)), want) {
		t.Errorf("the adult has %v, want %v", adult.channels, want)
	}
	if want := sorted("cartoons", "drawing"); !slices.Equal(slices.Sorted(slices.Values(child.channels)), want) || !slices.Equal(child.open, child.channels) {
		t.Errorf("the child has %v, and open %v; want %v, all open by their own rating", child.channels, child.open, want)
	}
	if got := h.reach(h.admin, h.id("boss")); !slices.Equal(got.targets, []string{tvReachAll}) || got.channels != nil {
		t.Errorf("an administrator has %+v, want every channel", got)
	}

	// Each is what an administrator or a source did here after the backup.
	for _, change := range []struct {
		name, do     string
		args         []any
		adult, child bool
	}{
		{"nothing", `SELECT 1`, nil, false, false},
		{"the group lost its source", `DELETE FROM tv_access_targets WHERE access_group_id = $1`, []any{h.group}, true, true},
		{"the account was given nothing of its own", `UPDATE users SET live_access = 'none' WHERE id = $1`, []any{h.user}, true, true},
		{"the account was given everything", `UPDATE users SET live_access = 'all' WHERE id = $1`, []any{h.user}, false, false},
		{"the child lost the collection", `DELETE FROM tv_access_targets WHERE profile_id = $1`, []any{h.id("child")}, false, true},
		{"a channel was left out of the collection", `INSERT INTO tv_collection_left_out (collection_id, channel_id) VALUES ($1, $2)`, []any{h.id("col"), h.id("drawing")}, false, true},
		{"a channel waits again", `DELETE FROM tv_collection_allowed WHERE channel_id = $1`, []any{h.id("drawing")}, false, true},
		{"a channel was turned off", `UPDATE tv_channels SET enabled = false WHERE id = $1`, []any{h.id("held")}, true, false},
		{"a channel is no longer listed", `UPDATE tv_channels SET present = false WHERE id = $1`, []any{h.id("held")}, true, false},
		{"the source was turned off", `UPDATE tv_sources SET enabled = false WHERE id = $1`, []any{h.id("src")}, true, true},
		{"the child got a lower limit", `UPDATE user_profiles SET max_content_rating = 'TV-G' WHERE id = $1`, []any{h.id("child")}, false, true},
		{"the channels lost their rating", `UPDATE tv_channels SET content_rating = '' WHERE source_id = $1`, []any{h.id("src")}, false, true},
		{"the child may open programs without a rating", `UPDATE tv_access_targets SET strict = false WHERE profile_id = $1`, []any{h.id("child")}, false, false},
	} {
		h.exec(`SAVEPOINT change`)
		h.exec(change.do, change.args...)
		if live := h.reach(h.user, h.id("adult")); adult.widerThan(live) != change.adult {
			t.Errorf("%s: the adult's backup %+v over %+v, wider %v, want %v", change.name, adult, live, !change.adult, change.adult)
		}
		if live := h.reach(h.user, h.id("child")); child.widerThan(live) != change.child {
			t.Errorf("%s: the child's backup %+v over %+v, wider %v, want %v", change.name, child, live, !change.child, change.child)
		}
		h.exec(`ROLLBACK TO SAVEPOINT change`)
	}
	// The other way round: programs without a rating were open then only.
	h.exec(`UPDATE tv_access_targets SET strict = false WHERE profile_id = $1`, h.id("child"))
	if open := h.reach(h.user, h.id("child")); !open.widerThan(child) {
		t.Errorf("a backup in which programs without a rating were open to the child, %+v, is not wider than %+v", open, child)
	}
}

// TestABackupFromBeforeSettingsReadsAsItsUpgradeDB: a backup that still has
// allowances is compared by what the upgrade makes of it once it is restored.
func TestABackupFromBeforeSettingsReadsAsItsUpgradeDB(t *testing.T) {
	h := newLiveHousehold(t)
	h.settings()
	// Given before there was strict, a collection opens those programs too.
	h.exec(`UPDATE tv_access_targets SET strict = false WHERE profile_id = $1`, h.id("child"))
	profiles := map[string]int64{"adult": h.user, "child": h.user, "boss": h.admin}
	live := map[string]tvReach{}
	for name, user := range profiles {
		live[name] = h.reach(user, h.id(name))
	}
	h.beforeSettings()
	allowed := func(sql string, args ...any) {
		h.exec(`INSERT INTO tv_access_allowances `+sql, args...)
	}
	allowed(`(access_group_id, target, source_id) VALUES ($1, 'source', $2)`, h.group, h.id("src"))
	allowed(`(user_id, profile_id, target, collection_id) VALUES ($1, $2, 'collection', $3)`, h.user, h.id("child"), h.id("col"))
	check := func(when string, wider map[string]bool) {
		t.Helper()
		for name, user := range profiles {
			if got := h.reach(user, h.id(name)); got.widerThan(live[name]) != wider[name] {
				t.Errorf("%s: %s %+v over %+v, want wider %v", when, name, got, live[name], wider[name])
			}
		}
	}
	check("the same access", nil)
	h.exec(`SAVEPOINT more`)
	allowed(`(user_id, target, source_id, source_group) VALUES ($1, 'source_group', $2, 'News')`, h.user, h.id("src2"))
	check("the account allowed one more group", map[string]bool{"adult": true, "child": true})
	h.exec(`ROLLBACK TO SAVEPOINT more`)
	h.exec(`DELETE FROM server_settings WHERE key = 'tv.access_mode'`)
	check("everyone mode", map[string]bool{"adult": true, "child": true})

	// One from before a collection could follow several groups: its row names
	// the one it follows.
	h.exec(`INSERT INTO server_settings (key, value) VALUES ('tv.access_mode', 'restricted')`)
	h.exec(`SAVEPOINT older`)
	h.exec(`ALTER TABLE tv_collections ADD COLUMN follow_source_id text, ADD COLUMN follow_group text`)
	h.exec(`UPDATE tv_collections SET follow_source_id = $2, follow_group = 'Kids' WHERE id = $1`, h.id("col"), h.id("src"))
	h.exec(`DROP TABLE tv_collection_groups, tv_collection_left_out CASCADE`)
	check("a collection that follows one group", nil)
	if got := h.reach(h.user, h.id("child")); len(got.channels) != 2 {
		t.Errorf("the child's backup reads %v, want the two channels of the group its collection follows", got.channels)
	}
	h.exec(`ROLLBACK TO SAVEPOINT older`)
	h.exec(`DELETE FROM server_settings WHERE key = 'tv.access_mode'`)

	// And one from before allowances, which had grants and no mode.
	h.exec(`DROP TABLE tv_access_allowances, tv_access_targets CASCADE`)
	h.exec(`INSERT INTO tv_profile_collection_grants (user_id, profile_id, collection_id) VALUES ($1, $2, $3)`, h.user, h.id("child"), h.id("col"))
	check("before allowances", map[string]bool{"adult": true, "child": true})
}

// checkRestoredLiveAccess: a full restore brings Live access back, and the
// restore's authority check reads it: the account's own setting and what was
// added to its profile.
func checkRestoredLiveAccess(t *testing.T, restored *pgxpool.Pool, seed roundTripSeed) {
	t.Helper()
	ctx := t.Context()
	tx, err := restored.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	accounts, err := readAuthority(ctx, tx, []int{int(seed.userID)})
	if err != nil {
		t.Fatal(err)
	}
	key := func(collection string) string {
		return tvTargetKey(liveaccess.Target{Kind: liveaccess.TargetCollection, CollectionID: collection})
	}
	got := accounts[int(seed.userID)].profiles[seed.profileID].tvReach
	if want := []string{key(seed.collections[0])}; !slices.Equal(got.targets, want) {
		t.Errorf("the restored account has %v, want %v", got.targets, want)
	}
	if want := []string{key(seed.collections[1]), "open " + key(seed.collections[1])}; !slices.Equal(got.own, want) {
		t.Errorf("the restored profile has %v of its own, want %v", got.own, want)
	}
}

// TestInviteePolicyCountsLiveAccessDB: an invitation, an invite code or an
// auto-provisioning binding carried through a restore must not make accounts
// with live channels this server would not give them. The account one would
// create has what its access group has.
func TestInviteePolicyCountsLiveAccessDB(t *testing.T) {
	db := newAccessTx(t)
	group := db.insert(`INSERT INTO access_groups (name, live_access) VALUES ($1, 'none') RETURNING id`, db.id("invited"))
	defaultGroup := db.insert(`UPDATE access_groups SET live_access = 'none' WHERE is_default RETURNING id`)
	db.source("src")
	db.channel("ch", "src", "")
	const invited, code, admin = "an invitation to a group", "an invite code (the default group)", "an administrator's invitation"
	grants := map[string]inviteeGrant{invited: {role: models.RoleUser, groupID: &group}, code: {role: models.RoleUser}, admin: {role: models.RoleAdmin}}
	policies := func() map[string]grantPolicy {
		t.Helper()
		out := map[string]grantPolicy{}
		for name, g := range grants {
			p, err := inviteePolicy(t.Context(), db.tx, g)
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			out[name] = p
		}
		return out
	}
	live := policies()
	check := func(backup string, wider ...string) {
		t.Helper()
		for name, restored := range policies() {
			if got := restored.widerThan(live[name]); got != slices.Contains(wider, name) {
				t.Errorf("backup with %s, %s: wider %v", backup, name, got)
			}
		}
	}
	check("the same")
	db.exec(`UPDATE access_groups SET live_access = 'all' WHERE id = ANY ($1)`, []int64{group, defaultGroup})
	check("every channel for both groups", invited, code)
	db.exec(`UPDATE access_groups SET live_access = 'none' WHERE id = $1`, defaultGroup)
	db.exec(`UPDATE access_groups SET live_access = 'chosen' WHERE id = $1`, group)
	db.exec(`INSERT INTO tv_access_targets (access_group_id, target, source_id) VALUES ($1, 'source', $2)`, group, db.id("src"))
	check("the source for the invited group", invited)
	db.beforeSettings()
	check("nothing allowed in restricted mode")
	db.exec(`DELETE FROM server_settings WHERE key = 'tv.access_mode'`)
	check("everyone mode", invited, code)
}

// TestNewAccountJoinsAGroupOnlyWithinItsLiveTVReachDB: a new account joins
// the access group of its name only if what the group has of Live here is no
// more than what the account had in the backup.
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
	// Large groups exercise both the string bound and the account size limit.
	// Escaping '<' in JSON would put even one subject's targets over 1 MiB.
	allowGroup := func(what string) {
		t.Helper()
		dbExec(t, f.pool, `DELETE FROM tv_access_targets WHERE access_group_id = $1`, group)
		mode := "chosen"
		if what == "all" || what == "none" {
			mode = what
		}
		dbExec(t, f.pool, `UPDATE access_groups SET live_access = $2 WHERE id = $1`, group, mode)
		switch what {
		case "source":
			dbExec(t, f.pool, `INSERT INTO tv_access_targets (access_group_id, target, source_id) VALUES ($1, 'source', $2)`, group, source)
		case "groups-a", "groups-b":
			dbExec(t, f.pool, `INSERT INTO tv_access_targets (access_group_id, target, source_id, source_group)
				SELECT $1, 'source_group', $2, lpad(n::text, $3, '<') || right($4::text, 1)
				FROM generate_series(1, $5::int) n`, group, source, 999, what, tv.MaxAccessTargets)
		}
	}
	for i, c := range []struct {
		name         string
		backup, here string
		sameServer   bool
		widened      bool
	}{
		{"the group allowed after the backup", "none", "all", false, true},
		{"the group allowed then and now", "all", "all", false, false},
		{"the group allowed nothing then and now", "none", "none", false, false},
		{"the same source then and now, on this server", "source", "source", true, false},
		{"a source in another server's backup", "source", "source", false, true},
		{"maximum group labels round trip", "groups-a", "groups-a", true, false},
		{"the last byte of each group changed", "groups-a", "groups-b", true, true},
	} {
		name := fmt.Sprintf("tvreach%d-%s", i, sfx)
		account := testAccount(t, f.pool, name, fakeHash("hash-"+name), &group, nil)
		testProfile(t, f.pool, account, name+"-main", "Main", true, "")
		allowGroup(c.backup)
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
