package metadata

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"

	"github.com/Silo-Server/silo-server/internal/models"
)

func episodeRefreshDebtTestPool(t *testing.T) (*pgxpool.Pool, *seasonEpisodeQueryTracer) {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	config, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	tracer := &seasonEpisodeQueryTracer{}
	config.ConnConfig.Tracer = tracer
	config.MaxConns = 1
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	// A session-local table isolates these assertions from the database's
	// catalog and avoids requiring an entire migrated Silo deployment.
	_, err = pool.Exec(ctx, `CREATE TEMP TABLE episodes (content_id TEXT PRIMARY KEY, series_id TEXT NOT NULL);
	CREATE TEMP TABLE metadata_refresh_debt (
		target_type TEXT NOT NULL, content_id TEXT NOT NULL, match_folder_id INTEGER, match_request_id UUID,
		priority INTEGER NOT NULL DEFAULT 0, reason_mask BIGINT NOT NULL DEFAULT 0,
		next_refresh_at TIMESTAMPTZ NOT NULL, claimed_at TIMESTAMPTZ,
		lease_expires_at TIMESTAMPTZ, last_attempt_at TIMESTAMPTZ, last_success_at TIMESTAMPTZ,
		attempt_count INTEGER NOT NULL DEFAULT 0, last_error TEXT NOT NULL DEFAULT '',
		updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(), PRIMARY KEY (target_type, content_id)
	)`)
	if err != nil {
		t.Fatal(err)
	}
	return pool, tracer
}

func TestRefreshSeriesEpisodeMetadataStateDebtQueries(t *testing.T) {
	pool, tracer := episodeRefreshDebtTestPool(t)
	ctx := t.Context()
	for _, count := range []int{1, 100, 1000} {
		for _, mixed := range []bool{false, true} {
			t.Run(fmt.Sprintf("episodes=%d/mixed=%t", count, mixed), func(t *testing.T) {
				if _, err := pool.Exec(ctx, `TRUNCATE metadata_refresh_debt, episodes`); err != nil {
					t.Fatal(err)
				}
				now := time.Now().UTC().Truncate(time.Microsecond)
				episodes := newFakeEpisodeRepo()
				items := newFakeItemRepo()
				items.items["series"] = &models.MediaItem{ContentID: "series"}
				for i := range count {
					id := fmt.Sprintf("episode-%d", i)
					episodes.episodes[id] = &models.Episode{ContentID: id, SeriesID: "series", Title: "Complete", TmdbID: "123"}
				}
				if _, err := pool.Exec(ctx, `INSERT INTO episodes SELECT 'episode-' || n, 'series' FROM generate_series(0, $1::int - 1) n`, count); err != nil {
					t.Fatal(err)
				}
				if mixed {
					episodes.episodes["incomplete"] = &models.Episode{ContentID: "incomplete", SeriesID: "series", Title: "TBA", TmdbID: "124", AirDate: &now}
					aired := now.Add(-36 * time.Hour)
					episodes.episodes["new"] = &models.Episode{ContentID: "new", SeriesID: "series", Title: "TBA", TmdbID: "125", AirDate: &aired}
				}
				_, err := pool.Exec(ctx, `INSERT INTO metadata_refresh_debt (target_type, content_id, next_refresh_at)
					SELECT 'episode', 'episode-' || n, NOW() FROM generate_series(0, $1::int - 1) n;
				`, count)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := pool.Exec(ctx, `INSERT INTO metadata_refresh_debt (target_type, content_id, next_refresh_at)
					VALUES ('item', 'episode-0', NOW()), ('episode', 'unrelated', NOW())`); err != nil {
					t.Fatal(err)
				}
				if mixed {
					if _, err := pool.Exec(ctx, `INSERT INTO metadata_refresh_debt (target_type, content_id, next_refresh_at, attempt_count)
						VALUES ('episode', 'incomplete', NOW(), $1)`, refreshDebtEpisodeTerminalAttempts); err != nil {
						t.Fatal(err)
					}
				}
				service := &MetadataService{itemRepo: items, episodeRepo: episodes, refreshDebtRepo: NewRefreshDebtRepository(pool)}
				tracer.reset()
				started := time.Now()
				service.refreshSeriesEpisodeMetadataState(ctx, "series", now)
				queries := tracer.count()
				t.Logf("complete=%d mixed=%t queries=%d elapsed=%s", count, mixed, queries, time.Since(started))
				wantQueries := 2
				if mixed {
					wantQueries += 2
				}
				if queries != wantQueries {
					t.Fatalf("queries = %d, want %d", queries, wantQueries)
				}
				var remaining int
				if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM metadata_refresh_debt`).Scan(&remaining); err != nil {
					t.Fatal(err)
				}
				wantRemaining := 2
				if mixed {
					wantRemaining += 2
					debt, err := service.refreshDebtRepo.GetTarget(ctx, RefreshTargetEpisode, "incomplete")
					if err != nil || debt.ReasonMask != RefreshDebtReasonEpisodeIncomplete || !debt.NextRefreshAt.Equal(now.Add(48*time.Hour)) {
						t.Fatalf("incomplete debt = %#v, error = %v", debt, err)
					}
					// A row that is not parked keeps its ordinary first wait.
					debt, err = service.refreshDebtRepo.GetTarget(ctx, RefreshTargetEpisode, "new")
					if err != nil || !debt.NextRefreshAt.Equal(now.Add(24*time.Hour)) {
						t.Fatalf("new debt = %#v, error = %v", debt, err)
					}
				}
				if remaining != wantRemaining || items.items["series"].EpisodeMetadataIncomplete != mixed {
					t.Fatalf("remaining debt = %d, want %d; series incomplete = %t", remaining, wantRemaining, items.items["series"].EpisodeMetadataIncomplete)
				}
			})
		}
	}
}

// An episode matched only by a plugin used to stay in debt after every scan.
// The episode is shared. Only its second library allows the installation
// that supplied the ID, though both have a provider with the same slug.
func TestCustomEpisodeMatchClearsDebtDB(t *testing.T) {
	ctx := t.Context()
	pool := chainBuiltinTestPool(t)
	f := newIdentifyLockFixture(pool)
	debts := NewRefreshDebtRepository(pool)
	f.service.refreshDebtRepo = debts
	series, _, _ := insertRenumberTestSeries(t, pool, 760_000_000, "Custom episodes")
	ids := seedEpisodeRows(t, f, series, "", "", "", "")
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM metadata_refresh_debt WHERE target_type = 'episode' AND content_id = ANY($1)`, ids)
	})
	var nfoID int
	if err := pool.QueryRow(ctx, `SELECT id FROM plugin_installations WHERE plugin_id = 'silo.builtin'`).Scan(&nfoID); err != nil {
		t.Fatal(err)
	}
	f.service.chainRepo = NewChainRepository(pool)
	var source, folder int
	for range 2 {
		source = insertTestInstallation(t, pool, "plugin", true)
		insertTestCapability(t, pool, source, "video", `{"default_enabled":false}`)
		folder = insertTestFolder(t, pool, "series")
		if err := f.service.chainRepo.SetChain(ctx, folder, []ChainEntry{
			{PluginInstallationID: nfoID, CapabilityID: "nfo", ContentLevel: "episode", Enabled: true, Priority: 1},
			{PluginInstallationID: source, CapabilityID: "video", ContentLevel: "episode", Enabled: true, Priority: 2},
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO episode_libraries (episode_id, media_folder_id) SELECT unnest($1::text[]), $2`, ids, folder); err != nil {
			t.Fatal(err)
		}
	}
	// Episode 4 is also in a library that reads NFO files only.
	local := insertTestFolder(t, pool, "series")
	if err := f.service.chainRepo.SetChain(ctx, local, []ChainEntry{{PluginInstallationID: nfoID, CapabilityID: "nfo", ContentLevel: "episode", Enabled: true, Priority: 1}}); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO episode_libraries (episode_id, media_folder_id) VALUES ($1, $2)`, ids[3], local); err != nil {
		t.Fatal(err)
	}
	f.service.refreshSeriesEpisodeMetadataState(ctx, series, time.Now())
	f.service.pluginResolver = staticPluginClient{&fakePluginMetadataClient{
		episodesResp: &pluginv1.GetEpisodesResponse{Episodes: []*pluginv1.EpisodeRecord{
			{SeasonNumber: 1, EpisodeNumber: 1, Title: "First", ProviderId: "video-a", AirDate: "2020-01-01", Runtime: 5, StillPath: "https://example.org/first.jpg"},
			{SeasonNumber: 1, EpisodeNumber: 2, Title: "Episode 2", ProviderId: "video-b"},
		}},
	}}
	root := t.TempDir()
	paths := make(map[int][]string)
	for number, data := range map[int]string{1: "<title>Local first</title>", 3: `<title>Third</title><uniqueid type="video">video-c</uniqueid>`,
		4: `<title>Fourth</title><uniqueid type="sonarr" default="true">4</uniqueid>`} {
		base := filepath.Join(root, fmt.Sprintf("Show S01E%02d", number))
		paths[number] = []string{base + ".mkv"}
		if err := os.WriteFile(base+".mkv", nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(base+".nfo", []byte("<episodedetails>"+data+"</episodedetails>"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	child := seriesChildLocalContext{episodeFilePaths: map[int]map[int][]string{1: paths}}
	providerIDs := map[string]string{"video": "channel"}
	results, _, _, err := f.service.fetchTargetEpisodeResults(ctx, providerIDs, folder, "en", 1, 0, child, false, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 4 || results[0].Title != "Local first" {
		t.Fatalf("expected NFO-first results, got %+v", results)
	}
	item, err := f.items.GetByID(ctx, series)
	if err != nil {
		t.Fatal(err)
	}
	refresh := func() {
		t.Helper()
		if _, err := f.service.persistSeasonsAndEpisodes(ctx, item, providerIDs, "en", "en", nil, results, MergeReplaceUnlocked); err != nil {
			t.Fatal(err)
		}
	}
	check := func(id string, incomplete bool) {
		t.Helper()
		ep, err := f.episodes.GetByID(ctx, id)
		if err == nil {
			err = LoadEpisodeMatches(ctx, f.episodes, ep)
		}
		if err != nil {
			t.Fatal(err)
		}
		_, err = debts.GetTarget(ctx, RefreshTargetEpisode, id)
		if (incomplete && err != nil) || (!incomplete && !errors.Is(err, ErrRefreshDebtNotFound)) ||
			EpisodeHasActionableMetadataDebt(ep, time.Now()) != incomplete {
			t.Errorf("episode %d (%q) debt lookup = %v, want incomplete = %t", ep.EpisodeNumber, ep.Title, err, incomplete)
		}
	}
	refresh()
	check(ids[0], false)
	check(ids[1], true)
	check(ids[2], false)
	// Sonarr's row number names no provider here, so the plugin may still list
	// the episode.
	check(ids[3], true)
	if _, err := pool.Exec(ctx, `DELETE FROM episode_libraries WHERE episode_id = $1`, ids[3]); err != nil {
		t.Fatal(err)
	}
	results = results[:3]
	results[1].Title = "Second"
	refresh()
	check(ids[1], false)
	if stored, err := f.items.GetByID(ctx, series); err != nil || stored.EpisodeMetadataIncomplete {
		t.Errorf("series still incomplete after all episodes matched, err = %v", err)
	}
	// Disabling an installation stops new fetches but does not erase a match.
	if _, err := pool.Exec(ctx, `UPDATE plugin_installations SET enabled = false WHERE id = $1`, source); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM episode_libraries WHERE media_folder_id = $1 AND episode_id = $2`, folder, ids[0]); err != nil {
		t.Fatal(err)
	}
	f.service.refreshSeriesEpisodeMetadataState(ctx, series, time.Now())
	check(ids[0], true)
	check(ids[1], false)
}
