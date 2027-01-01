package sections

import (
	"context"
	"encoding/json"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

// Continue Watching drops an episode once every file of it is gone: the scan
// keeps the episode in the catalog with its files marked missing but drops its
// library membership, and a card for it would fail to play. An episode with a
// present file keeps its card. Files are seeded with the membership the scan
// keeps for them: one row per library that holds a present file.
func TestContinueWatchingSkipsEpisodesWithNoPresentFilePostgres(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect test database: %v", err)
	}
	t.Cleanup(pool.Close)

	prefix := "continue-missing-" + uuid.NewString()[:8] + "-"
	var library, userID int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('series', $1, true) RETURNING id`, prefix+"lib").Scan(&library); err != nil {
		t.Fatalf("seed library: %v", err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO users (username, email, password_hash, role) VALUES ($1, $2, '', 'user') RETURNING id`, prefix+"user", prefix+"user@example.test").Scan(&userID); err != nil {
		t.Fatalf("seed user: %v", err)
	}
	t.Cleanup(func() {
		bg := context.Background()
		_, _ = pool.Exec(bg, `DELETE FROM users WHERE id = $1`, userID)
		_, _ = pool.Exec(bg, `DELETE FROM media_files WHERE media_folder_id = $1`, library)
		_, _ = pool.Exec(bg, `DELETE FROM episodes WHERE series_id LIKE $1`, prefix+"%")
		_, _ = pool.Exec(bg, `DELETE FROM media_items WHERE content_id LIKE $1`, prefix+"%")
		_, _ = pool.Exec(bg, `DELETE FROM media_folders WHERE id = $1`, library)
	})
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}

	// Two shows, so the row's one-card-per-series collapse plays no part.
	// The deleted episode was watched last and would lead the row.
	present, deleted := prefix+"present-e1", prefix+"deleted-e1"
	now := time.Now().UTC()
	for i, ep := range []struct {
		id      string
		missing bool
	}{{present, false}, {deleted, true}} {
		series := ep.id + "-series"
		exec(`INSERT INTO media_items (content_id, type, title, status) VALUES ($1, 'series', $1, 'matched')`, series)
		exec(`INSERT INTO media_item_libraries (content_id, media_folder_id, first_seen_at) VALUES ($1, $2, now())`, series, library)
		exec(`INSERT INTO episodes (content_id, series_id, season_number, episode_number, title, overview, runtime, rating_imdb) VALUES ($1, $2, 1, 1, 'Episode', '', 0, 0)`, ep.id, series)
		var missingSince *time.Time
		if ep.missing {
			missingSince = &now
		}
		exec(`WITH f AS (INSERT INTO media_files (content_id, episode_id, media_folder_id, file_path, missing_since) VALUES ($1, $2, $3, $4, $5) RETURNING episode_id, media_folder_id, missing_since) INSERT INTO episode_libraries (episode_id, media_folder_id) SELECT episode_id, media_folder_id FROM f WHERE missing_since IS NULL`, series, ep.id, library, "/"+ep.id+".mkv", missingSince)
		exec(`INSERT INTO user_watch_progress (user_id, profile_id, media_item_id, position_seconds, duration_seconds, updated_at) VALUES ($1, 'p1', $2, 50, 120, $3)`,
			userID, ep.id, now.Add(time.Duration(i)*time.Minute))
	}

	fetcher := NewFetcher(pool)
	checkPicks := func(filter catalog.AccessFilter, want ...string) {
		t.Helper()
		items, _, err := fetcher.FetchPresentEpisodesByContentIDs(ctx, []string{present, deleted}, filter)
		if err != nil {
			t.Fatal(err)
		}
		if ids := contentIDs(items); !slices.Equal(ids, want) {
			t.Fatalf("Watch Tonight episodes = %v, want %v", ids, want)
		}
	}
	checkPicks(catalog.AccessFilter{}, present)

	// Later, the deleted episode's show is also in a second library that still
	// has the file: the home row keeps the card, but the first library's own
	// row counts only its own files.
	var other int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('series', $1, true) RETURNING id`, prefix+"other").Scan(&other); err != nil {
		t.Fatalf("seed second library: %v", err)
	}
	t.Cleanup(func() {
		bg := context.Background()
		_, _ = pool.Exec(bg, `DELETE FROM media_files WHERE media_folder_id = $1`, other)
		_, _ = pool.Exec(bg, `DELETE FROM media_item_libraries WHERE media_folder_id = $1`, other)
		_, _ = pool.Exec(bg, `DELETE FROM media_folders WHERE id = $1`, other)
	})
	keepInOther := func() {
		exec(`INSERT INTO media_item_libraries (content_id, media_folder_id, first_seen_at) VALUES ($1, $2, now())`, deleted+"-series", other)
		exec(`WITH f AS (INSERT INTO media_files (content_id, episode_id, media_folder_id, file_path) VALUES ($1, $2, $3, $4) RETURNING episode_id, media_folder_id) INSERT INTO episode_libraries (episode_id, media_folder_id) SELECT episode_id, media_folder_id FROM f`, deleted+"-series", deleted, other, "/other/"+deleted+".mkv")
	}

	// Two started movies, one of them only in the second library.
	shared, closed := prefix+"movie-shared", prefix+"movie-closed"
	startMovies := func() {
		for id, libraries := range map[string][]int{shared: {library, other}, closed: {other}} {
			exec(`INSERT INTO media_items (content_id, type, title, status) VALUES ($1, 'movie', $1, 'matched')`, id)
			exec(`INSERT INTO media_item_libraries (content_id, media_folder_id, first_seen_at) SELECT $1, unnest($2::int[]), now()`, id, libraries)
			exec(`INSERT INTO user_watch_progress (user_id, profile_id, media_item_id, position_seconds, duration_seconds) VALUES ($1, 'p1', $2, 50, 120)`, userID, id)
		}
	}

	fetcher.StoreProvider = pgstore.NewPostgresProvider(pool)
	for _, tc := range []struct {
		name         string
		setup        func()
		libraryID    *int
		rowLibraries []int
		filter       catalog.AccessFilter
		want         []string
	}{
		{"home", nil, nil, nil, catalog.AccessFilter{}, []string{present}},
		{"home, file kept in second library", keepInOther, nil, nil, catalog.AccessFilter{}, []string{deleted, present}},
		{"first library", nil, &library, nil, catalog.AccessFilter{}, []string{present}},
		{"row set to the first library", nil, nil, []int{library}, catalog.AccessFilter{}, []string{present}},
		// A row set to both libraries still counts only the ones the viewer may open.
		{"both libraries, viewer allowed the first", nil, nil, []int{library, other}, catalog.AccessFilter{AllowedLibraryIDs: []int{library}}, []string{present}},
		// Playback marks a file missing without a scan, so the membership stays
		// until the next scan; the card still goes at once.
		{"last file marked missing by playback", func() { exec(`UPDATE media_files SET missing_since = now() WHERE episode_id = $1`, present) }, nil, nil, catalog.AccessFilter{}, []string{deleted}},
		// The row's own filter never brings back a title from a library the
		// viewer can no longer open.
		{"both libraries, a movie only in the one the viewer lost", startMovies, nil, []int{library, other}, catalog.AccessFilter{AllowedLibraryIDs: []int{library}}, []string{shared}},
	} {
		if tc.setup != nil {
			tc.setup()
		}
		got, err := fetcher.FetchOne(ctx, ResolvedSection{
			ID: "continue-watching", SectionType: SectionContinueWatching, Title: "Continue Watching", ItemLimit: 10,
			Config: continueWatchingRowConfig(t, tc.rowLibraries),
		}, tc.libraryID, tc.filter.AllowedLibraryIDs, userID, "p1", tc.filter)
		if err != nil {
			t.Fatalf("%s: FetchOne: %v", tc.name, err)
		}
		if ids := contentIDs(got.Items); !slices.Equal(ids, tc.want) {
			t.Fatalf("%s row = %v, want %v", tc.name, ids, tc.want)
		}
	}
	checkPicks(catalog.AccessFilter{}, deleted)
	checkPicks(catalog.AccessFilter{AllowedLibraryIDs: []int{library}})
}

// continueWatchingRowConfig is a Continue Watching row's saved config, with a
// library filter when libraryIDs is set.
func continueWatchingRowConfig(t *testing.T, libraryIDs []int) json.RawMessage {
	t.Helper()
	if libraryIDs == nil {
		return ContinueTypeConfig(ContinueTypeWatching)
	}
	config, err := json.Marshal(map[string]any{"continue_type": ContinueTypeWatching, "filter_library_ids": libraryIDs})
	if err != nil {
		t.Fatal(err)
	}
	return config
}
