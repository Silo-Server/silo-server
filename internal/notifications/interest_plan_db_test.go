package notifications

import (
	"context"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

// After five runs on one connection PostgreSQL may keep a statement's plan for
// the average viewer. Where most viewers watched little, that plan reads
// everything a viewer has watched, so recomputing a heavy viewer's series read
// all of it again for each one. Both reads a recompute makes of the progress
// table must stay small however often a connection has made them. The test
// counts the blocks read, because the bad plan can name the same index as the
// good one.
func TestInterestReadsStaySmallForAHeavyViewerDB(t *testing.T) {
	f := newDriftFixture(t)
	ctx := t.Context()
	const watched = `INSERT INTO user_watch_progress (user_id, profile_id, media_item_id, position_seconds, duration_seconds, completed, updated_at) `
	f.exec(watched+`SELECT $1, 'light ' || n, $2 || 'title', 0, 1800, true, now() FROM generate_series(1, 4000) n`, f.userID, f.prefix)
	f.exec(watched+`SELECT $1, $2, $3 || n, CASE WHEN n % 8 = 0 THEN 600 ELSE 0 END, 1800, n % 8 > 0, now()
		FROM generate_series(1, 20000) n`, f.userID, driftProfile, f.prefix)
	// With many long series, the average plan expects to look up many episodes
	// and prefers to read the viewer's whole progress instead.
	var long []string
	for n := range 60 {
		name := fmt.Sprintf("long %d", n)
		f.series(name, []int{f.shown}, nil, 0)
		long = append(long, f.id(name))
	}
	f.exec(`INSERT INTO episodes (content_id, series_id, season_id, season_number, episode_number, title)
		SELECT s || '-e' || n, s, s || '-s1', 1, n, 'E' || n FROM unnest($1::text[]) s, generate_series(4, 40) n`, long)
	f.exec(`INSERT INTO media_files (media_folder_id, file_path, episode_id)
		SELECT $2, '/' || s || '/e' || n || '.mkv', s || '-e' || n FROM unnest($1::text[]) s, generate_series(4, 40) n`, long, f.shown)
	id := long[0]
	f.exec(`ANALYZE user_watch_progress, episodes, media_files`)

	config := f.pool.Config()
	config.MaxConns = 1
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	updater := NewInterestUpdater(pool, NewInterestRepository(pool), pgstore.NewPostgresProvider(pool), allLibrariesScope{})
	blocks := func() (read int) {
		t.Helper()
		if _, err := pool.Exec(ctx, `SELECT pg_stat_force_next_flush()`); err != nil {
			t.Fatal(err)
		}
		if err := pool.QueryRow(ctx, `SELECT heap_blks_read + heap_blks_hit + idx_blks_read + idx_blks_hit
			FROM pg_statio_user_tables WHERE relid = 'user_watch_progress'::regclass`).Scan(&read); err != nil {
			t.Fatal(err)
		}
		return read
	}
	keys, err := updater.loadEpisodeKeys(ctx, []string{id})
	if err != nil {
		t.Fatal(err)
	}
	var episodes []string
	for episode := range keys[id] {
		episodes = append(episodes, episode)
	}
	for name, read := range map[string]func() error{
		"started episodes": func() error {
			_, err := updater.postgresStartedEpisodes(ctx, f.userID, driftProfile, episodes)
			return err
		},
		"next up episode": func() error {
			_, err := updater.nextUpEpisode(ctx, f.userID, driftProfile, id, EpisodeKey(1, 2), []string{id + "-e1"})
			return err
		},
	} {
		// Eight runs take the connection past the five after which a plan may
		// be kept.
		const runs = 8
		for range runs {
			if err := read(); err != nil {
				t.Fatal(err)
			}
		}
		before := blocks()
		for range runs {
			if err := read(); err != nil {
				t.Fatal(err)
			}
		}
		perRun := (blocks() - before) / runs
		t.Logf("%s: %d blocks of user_watch_progress a run", name, perRun)
		if perRun > 200 {
			t.Errorf("%s: a run read %d blocks of user_watch_progress, want at most 200", name, perRun)
		}
	}
}

type allLibrariesScope struct{}

func (allLibrariesScope) Resolve(_ context.Context, input access.ResolveInput) (access.Scope, error) {
	return access.Scope{UserID: input.UserID, ProfileID: input.ProfileID}, nil
}
