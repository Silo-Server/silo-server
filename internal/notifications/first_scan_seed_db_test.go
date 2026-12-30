package notifications

import (
	"log/slog"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// firstScanSeedDB gives the test empty tables of its own: startup seeding visits
// every library in the database.
func firstScanSeedDB(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool := schemaDB(t, "first_scan_seed_")
	for _, table := range []string{
		"media_folders", "media_items", "media_item_libraries", "media_files", "seasons", "episodes", "episode_libraries",
		"notification_first_scans", "notification_library_seed_state", "notification_content_seed_state",
		"episode_availability", "movie_availability", "item_availability", "release_events",
	} {
		if _, err := pool.Exec(t.Context(), `CREATE TABLE `+table+` (LIKE public.`+table+` INCLUDING ALL)`); err != nil {
			t.Fatal(err)
		}
	}
	return pool
}

func firstScanTestLibrary(t *testing.T, pool *pgxpool.Pool, libraryType string) (id int) {
	t.Helper()
	if err := pool.QueryRow(t.Context(), `INSERT INTO media_folders (type, name, enabled, last_scanned_at) VALUES ($1, $2, true, now()) RETURNING id`,
		libraryType, "first-scan-seed-"+uuid.NewString()).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// The startup task lists libraries first and records them later without release
// events. A first scan can end in between, and a title that arrived after it is
// news even when the startup task records it.
func TestStartupSeedingKeepsReleasesAddedAfterTheFirstScanDB(t *testing.T) {
	pool := firstScanSeedDB(t)
	repo := NewReleaseRepository(pool)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(t.Context(), query, args...); err != nil {
			t.Fatal(err)
		}
	}
	events := func(library int) (n int) {
		t.Helper()
		if err := pool.QueryRow(t.Context(), `SELECT count(*) FROM release_events WHERE library_id = $1`, library).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	for _, k := range flatItemKinds {
		library := firstScanTestLibrary(t, pool, "mixed")
		for _, title := range []struct{ name, added string }{{"old", "1 hour"}, {"new", "0"}} {
			id := uuid.NewString()
			exec(`INSERT INTO media_items (content_id, type, title, genres) VALUES ($1, $2, $3, '{}')`, id, k.ItemType, title.name)
			exec(`INSERT INTO media_files (media_folder_id, file_path, file_size, content_id, created_at) VALUES ($1, '/' || $2::text, 1, $2, now() - $3::interval)`, library, id, title.added)
			exec(`INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, id, library)
		}
		exec(`INSERT INTO notification_first_scans VALUES ($1, $2, now() - interval '1 minute')`, library, k.Kind)
		if _, _, err := repo.RecordItemAvailabilityForLibrary(t.Context(), k, library, false); err != nil {
			t.Fatal(err)
		}
		if got := events(library); got != 1 {
			t.Errorf("%s: %d release events, want 1 for the title added after the first scan", k.Kind, got)
		}
	}

	library := firstScanTestLibrary(t, pool, "mixed")
	series := uuid.NewString()
	exec(`INSERT INTO media_items (content_id, type, title, genres) VALUES ($1, 'series', 'Show', '{}')`, series)
	exec(`INSERT INTO seasons (content_id, series_id, season_number, poster_path) VALUES ($1 || '-s1', $1, 1, '')`, series)
	exec(`INSERT INTO episodes (content_id, series_id, season_id, season_number, episode_number, title, still_path)
		SELECT $1 || '-e' || n, $1, $1 || '-s1', 1, n, 'Episode', '' FROM generate_series(1, 2) n`, series)
	exec(`INSERT INTO episode_libraries (episode_id, media_folder_id, first_seen_at) VALUES ($1 || '-e1', $2, now() - interval '1 hour'), ($1 || '-e2', $2, now())`, series, library)
	exec(`INSERT INTO notification_first_scans VALUES ($1, 'episode', now() - interval '1 minute')`, library)
	if _, _, err := repo.RecordAvailabilityForLibrary(t.Context(), library, false); err != nil {
		t.Fatal(err)
	}
	if got := events(library); got != 1 {
		t.Errorf("episode: %d release events, want 1 for the episode added after the first scan", got)
	}
}

// A TV library that becomes a mixed one gets its films from its next full scan.
// That scan is the films' first, also when the startup task ran in between.
func TestLibraryTypeChangeGetsItsOwnFirstScanDB(t *testing.T) {
	pool := firstScanSeedDB(t)
	repo := NewReleaseRepository(pool)
	detector := NewAvailabilityDetector(repo)
	library := firstScanTestLibrary(t, pool, "series")
	if _, err := pool.Exec(t.Context(), `UPDATE media_folders SET last_scanned_at = NULL WHERE id = $1`, library); err != nil {
		t.Fatal(err)
	}
	if err := detector.MarkFullScan(t.Context(), library, AvailabilityKinds{Episodes: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(t.Context(), `UPDATE media_folders SET last_scanned_at = now() WHERE id = $1`, library); err != nil {
		t.Fatal(err)
	}
	system := &System{pool: pool, Releases: repo, logger: slog.Default()}
	if err := system.SeedAvailability(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	if err := detector.MarkFullScan(t.Context(), library, AvailabilityKinds{Episodes: true, Movies: true}); err != nil {
		t.Fatal(err)
	}
	var kinds int
	if err := pool.QueryRow(t.Context(), `SELECT count(*) FROM notification_first_scans WHERE library_id = $1`, library).Scan(&kinds); err != nil {
		t.Fatal(err)
	}
	if kinds != 2 {
		t.Errorf("%d kinds have the end of their first scan, want episodes and films", kinds)
	}
}
