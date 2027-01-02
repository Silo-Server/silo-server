package tv

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/database"
	"github.com/Silo-Server/silo-server/internal/database/dbtest"
	"github.com/Silo-Server/silo-server/internal/tv/liveaccess"
	"github.com/Silo-Server/silo-server/migrations"
)

// TestANewServerStartsWithoutLiveSourcesDB: the Default Group of a server that
// has no account yet has the virtual channels and no tuner or playlist, and
// nothing is told as changed. One that was set up keeps what it had, also while
// it has no account.
func TestANewServerStartsWithoutLiveSourcesDB(t *testing.T) {
	const version = 20270101043000
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, dbtest.Own(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	start := func() (got string) {
		t.Helper()
		if err := pool.QueryRow(ctx, `
			SELECT live_access || ' ' || COALESCE((SELECT string_agg(target, ',') FROM tv_access_targets WHERE access_group_id = g.id), '-')
				|| ' ' || (SELECT count(*) FROM tv_access_notice)
			FROM access_groups g WHERE is_default`).Scan(&got); err != nil {
			t.Fatal(err)
		}
		return got
	}
	if got := start(); got != "chosen virtual 0" {
		t.Errorf("a new server's Default Group: %q, want the virtual channels and no notice", got)
	}
	upgraded := func(setup, want string) {
		t.Helper()
		if err := database.MigrateDownTo(ctx, pool, migrations.FS, "sql", version-1); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, setup); err != nil {
			t.Fatal(err)
		}
		if err := database.RunMigrations(ctx, pool, migrations.FS, "sql"); err != nil {
			t.Fatal(err)
		}
		if got := start(); got != want {
			t.Errorf("after %s the Default Group: %q, want %q as before", setup, got, want)
		}
	}
	upgraded(`INSERT INTO server_settings (key, value) VALUES ('tv.access_mode', 'restricted')`, "none - 0")
	upgraded(`DELETE FROM server_settings WHERE key = 'tv.access_mode'; INSERT INTO users (username, role) VALUES ('first', 'admin')`, "all - 0")
}

// TestTheUpgradeOpensNothingDB runs the migration on databases of random
// servers, in both access modes, and compares what every profile saw by the
// rules before with the lineup the server builds after. Nobody may see a
// channel they did not, but for the automatic virtual channels of a limited
// profile; whatever else differs must be in the stored notice. Going back
// restores the allowances, and a server of the release before finds no table it
// could decide by.
func TestTheUpgradeOpensNothingDB(t *testing.T) {
	const version = 20270101043000
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, dbtest.Own(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	t.Cleanup(SetLiveChannelsOffered(func(context.Context) bool { return true }))
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	differences := map[string]int{}
	for seed := range uint64(24) {
		if err := database.MigrateDownTo(ctx, pool, migrations.FS, "sql", version-1); err != nil {
			t.Fatalf("seed %d: down: %v", seed, err)
		}
		exec(`TRUNCATE tv_channels, tv_collections, tv_access_allowances, tv_profile_collection_grants, access_groups, users, user_profiles CASCADE`)
		exec(`DELETE FROM tv_sources WHERE id <> 'scheduled'`)
		w := randomLegacyWorld(rand.New(rand.NewPCG(seed, 7)))
		storeLegacyWorld(t, exec, w)
		var before string
		allowances := `SELECT COALESCE(json_agg(a ORDER BY a.id), '[]')::text FROM tv_access_allowances a`
		if err := pool.QueryRow(ctx, allowances).Scan(&before); err != nil {
			t.Fatal(err)
		}
		if err := database.RunMigrations(ctx, pool, migrations.FS, "sql"); err != nil {
			t.Fatalf("seed %d: up: %v", seed, err)
		}
		var gone bool
		if err := pool.QueryRow(ctx, `SELECT to_regclass('tv_access_allowances') IS NULL AND to_regclass('tv_profile_collection_grants') IS NULL`).Scan(&gone); err != nil || !gone {
			t.Fatalf("seed %d: a server of the release before still finds its tables, %v", seed, err)
		}
		compareUpgraded(t, pool, w, fmt.Sprintf("seed %d (restricted %t)", seed, w.old.Restricted), differences)

		if err := database.MigrateDownTo(ctx, pool, migrations.FS, "sql", version-1); err != nil {
			t.Fatalf("seed %d: back: %v", seed, err)
		}
		var after string
		if err := pool.QueryRow(ctx, allowances).Scan(&after); err != nil || after != before {
			t.Fatalf("seed %d: going back gives %s, want %s (%v)", seed, after, before, err)
		}
	}
	for _, kind := range []string{"automatic", "lost", "same"} {
		if differences[kind] == 0 {
			t.Errorf("no server had a channel of kind %s", kind)
		}
	}
	t.Logf("channels: %v", differences)
}

func compareUpgraded(t *testing.T, pool *pgxpool.Pool, w legacyWorld, where string, differences map[string]int) {
	t.Helper()
	ctx := t.Context()
	notice := map[liveaccess.ProfileKey][2][]string{}
	var content []byte
	if err := pool.QueryRow(ctx, `SELECT COALESCE((SELECT content FROM tv_access_notice), '{}')`).Scan(&content); err != nil {
		t.Fatal(err)
	}
	var stored struct {
		Profiles []struct {
			UserID    int    `json:"user_id"`
			ProfileID string `json:"profile_id"`
			Lost      struct{ IDs []string }
			Automatic struct{ IDs []string }
		}
	}
	if err := json.Unmarshal(content, &stored); err != nil {
		t.Fatal(err)
	}
	for _, p := range stored.Profiles {
		notice[liveaccess.ProfileKey{UserID: p.UserID - 1, ProfileID: p.ProfileID}] = [2][]string{p.Lost.IDs, p.Automatic.IDs}
	}
	repo := NewRepository(pool)
	ahead := ratings{ahead: map[string]string{}}
	for key, p := range w.old.Profiles {
		old := w.viewer(key)
		l, err := repo.loadLineup(ctx, access.Scope{UserID: key.UserID + 1, ProfileID: key.ProfileID, MaturityLimits: p.Limits}, ahead)
		if err != nil {
			t.Fatalf("%s: lineup of %+v: %v", where, key, err)
		}
		for place, c := range w.base.channels {
			had, granted := old.sees(&c, w.in(place))
			_, err := l.channel(c.ID)
			has := err == nil
			neverPlayed := c.isLive() && old.limits.HidesUnadvised() && !granted
			switch {
			case has == had:
				differences["same"]++
			case has:
				differences["automatic"]++
				if c.isLive() || !slices.Contains(notice[key][1], c.ID) {
					t.Fatalf("%s: profile %+v %+v gained channel %+v, notice %v", where, key, p, c, notice[key])
				}
			case !neverPlayed:
				differences["lost"]++
				if !slices.Contains(notice[key][0], c.ID) {
					t.Fatalf("%s: profile %+v %+v lost channel %+v, which the notice doesn't say", where, key, p, c)
				}
			}
			if _, opened := l.granted[c.ID]; opened && !granted {
				// Its own virtual channels may be added one by one; a live one
				// it had another way must stay closed to unrated programs.
				if c.isLive() {
					t.Fatalf("%s: profile %+v %+v may watch unrated programs on %+v now", where, key, p, c)
				}
			}
		}
	}
}

// storeLegacyWorld writes a world as the release before stored it. Accounts are
// numbered from 1.
func storeLegacyWorld(t *testing.T, exec func(sql string, args ...any), w legacyWorld) {
	t.Helper()
	mode := "everyone"
	if w.old.Restricted {
		mode = "restricted"
	}
	exec(`INSERT INTO server_settings (key, value) VALUES ('tv.access_mode', $1) ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value`, mode)
	for _, id := range []string{"list-a", "list-b"} {
		exec(`INSERT INTO tv_sources (id, kind, name) VALUES ($1, 'playlist', $1)`, id)
	}
	for _, c := range w.base.channels {
		exec(`INSERT INTO tv_channels (id, source_id, source_channel_id, number, name, content_rating, source_group) VALUES ($1, $2, $1, $3, $1, $4, $5)`,
			c.ID, c.SourceID, c.Number, c.ContentRating, c.SourceGroup)
	}
	for _, c := range w.old.Collections {
		exec(`INSERT INTO tv_collections (id, name) VALUES ($1, $1)`, c.ID)
		for i, id := range c.Own {
			exec(`INSERT INTO tv_collection_channels (collection_id, channel_id, position) VALUES ($1, $2, $3)`, c.ID, id, i)
		}
		for i, g := range c.Follows {
			exec(`INSERT INTO tv_collection_groups (collection_id, source_id, source_group, position) VALUES ($1, $2, $3, $4)`, c.ID, g.SourceID, g.Group, i)
		}
		for _, id := range c.LeftOut {
			exec(`INSERT INTO tv_collection_left_out (collection_id, channel_id) VALUES ($1, $2)`, c.ID, id)
		}
	}
	allow := func(group, user, profile any, targets []liveaccess.LegacyTarget) {
		for _, target := range targets {
			kind := string(target.Kind)
			if target.All {
				kind = "all"
			}
			exec(`INSERT INTO tv_access_allowances (access_group_id, user_id, profile_id, target, source_id, source_group, collection_id)
				VALUES ($1, $2, $3, $4, NULLIF($5, ''), NULLIF($6, ''), NULLIF($7, ''))`, group, user, profile, kind, target.SourceID, target.Group, target.CollectionID)
		}
	}
	for id, targets := range w.old.Groups {
		exec(`INSERT INTO access_groups (id, name) OVERRIDING SYSTEM VALUE VALUES ($1::bigint, 'group ' || $1::bigint)`, id)
		allow(id, nil, nil, targets)
	}
	for id, a := range w.old.Accounts {
		role := "user"
		if a.Admin {
			role = "admin"
		}
		exec(`INSERT INTO users (id, username, role, access_group_id) VALUES ($1::int, 'user ' || $1::int, $2, NULLIF($3::bigint, 0))`, id+1, role, a.GroupID)
		allow(nil, id+1, nil, a.Targets)
	}
	for key, p := range w.old.Profiles {
		exec(`INSERT INTO user_profiles (id, user_id, name, is_child, max_content_rating, max_advisory_age, require_advisory_age) VALUES ($1, $2, $1, $3, $4, NULLIF($5::int, 0), $6)`,
			key.ProfileID, key.UserID+1, p.Child, p.Limits.MaxContentRating, p.Limits.MaxAdvisoryAge, p.Limits.RequireAdvisoryAge)
		allow(nil, key.UserID+1, key.ProfileID, p.Targets)
	}
}
