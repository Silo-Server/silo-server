package notifications

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

// firstScanLibrary adds files and titles to a library as scans and matching do.
type firstScanLibrary struct {
	t                    *testing.T
	pool                 *pgxpool.Pool
	id                   int
	kind, series, prefix string
}

func newFirstScanLibrary(t *testing.T, pool *pgxpool.Pool, libraryType string) *firstScanLibrary {
	t.Helper()
	prefix := fmt.Sprintf("first-scan-%d", time.Now().UnixNano())
	l := &firstScanLibrary{t: t, pool: pool, kind: libraryType, prefix: prefix, series: prefix + "-series"}
	l.create()
	return l
}

func (l *firstScanLibrary) create() {
	l.t.Helper()
	if err := l.pool.QueryRow(l.t.Context(), `INSERT INTO media_folders (type, name, enabled) VALUES ($1, $2, true) RETURNING id`,
		l.kind, l.prefix).Scan(&l.id); err != nil {
		l.t.Fatal(err)
	}
	id := l.id
	l.t.Cleanup(func() {
		ctx := context.WithoutCancel(l.t.Context())
		for _, table := range []string{"release_events", "episode_availability", "movie_availability", "item_availability"} {
			_, _ = l.pool.Exec(ctx, `DELETE FROM `+table+` WHERE library_id = $1`, id)
		}
		_, _ = l.pool.Exec(ctx, `DELETE FROM media_items WHERE content_id LIKE $1 || '%'`, l.prefix)
		_, _ = l.pool.Exec(ctx, `DELETE FROM media_folders WHERE id = $1`, id)
		// Triggers write these for every row above, deleted ones included.
		_, _ = l.pool.Exec(ctx, `DELETE FROM catalog_item_change_events WHERE library_id = $1`, id)
	})
	l.exec(`INSERT INTO media_items (content_id, type, title, genres) VALUES ($1, 'series', 'Show', '{}')`, l.series)
	l.exec(`INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, l.series, l.id)
	l.exec(`INSERT INTO seasons (content_id, series_id, season_number, poster_path) VALUES ($1 || '-s1', $1, 1, '')`, l.series)
}

// comeBack is an administrator deleting the library and adding it again.
func (l *firstScanLibrary) comeBack() {
	l.t.Helper()
	if err := catalog.NewFolderRepository(l.pool).Delete(l.t.Context(), l.id); err != nil {
		l.t.Fatal(err)
	}
	l.create()
}

func (l *firstScanLibrary) exec(query string, args ...any) {
	l.t.Helper()
	if _, err := l.pool.Exec(l.t.Context(), query, args...); err != nil {
		l.t.Fatal(err)
	}
}

// addFile is the scanner finding a file.
func (l *firstScanLibrary) addFile(name string) {
	l.t.Helper()
	l.exec(`INSERT INTO media_files (media_folder_id, file_path, file_size) VALUES ($1, $2, 1024)`, l.id, "/"+l.prefix+"/"+name)
}

// matchEpisode is a match worker linking a file to an episode.
func (l *firstScanLibrary) matchEpisode(name string, number int) {
	l.t.Helper()
	episode := fmt.Sprintf("%s-e%d", l.prefix, number)
	l.exec(`INSERT INTO episodes (content_id, series_id, season_id, season_number, episode_number, title, still_path) VALUES ($1, $2, $2 || '-s1', 1, $3, 'Episode', '')`,
		episode, l.series, number)
	l.exec(`WITH linked AS (
			UPDATE media_files SET content_id = $1, episode_id = $2 WHERE file_path = $3 RETURNING media_folder_id, created_at
		)
		INSERT INTO episode_libraries (episode_id, media_folder_id, first_seen_at) SELECT $2, media_folder_id, created_at FROM linked`,
		l.series, episode, "/"+l.prefix+"/"+name)
}

// matchItem is a match worker linking a file to a film or a book.
func (l *firstScanLibrary) matchItem(name, itemType string) {
	l.t.Helper()
	item := l.prefix + "-" + name
	l.exec(`INSERT INTO media_items (content_id, type, title, genres) VALUES ($1, $2, 'Title', '{}')`, item, itemType)
	l.exec(`UPDATE media_files SET content_id = $1 WHERE file_path = $2`, item, "/"+l.prefix+"/"+name)
	l.exec(`INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, item, l.id)
}

// events counts the library's release events. Next Up and Returning Shows read
// an episode's released_at instead, so both must agree.
func (l *firstScanLibrary) events() int {
	l.t.Helper()
	var events, episodeEvents, released int
	if err := l.pool.QueryRow(l.t.Context(), `
		SELECT count(*), count(*) FILTER (WHERE kind = 'episode'),
		       (SELECT count(*) FROM episode_availability WHERE library_id = $1 AND released_at IS NOT NULL)
		FROM release_events WHERE library_id = $1`, l.id).Scan(&events, &episodeEvents, &released); err != nil {
		l.t.Fatal(err)
	}
	if released != episodeEvents {
		l.t.Errorf("%d episodes are marked released, but %d have a release event", released, episodeEvents)
	}
	return events
}

// whileRecording runs scan and, while it waits to record what is available,
// meanwhile.
func (l *firstScanLibrary) whileRecording(scan, meanwhile func()) {
	l.t.Helper()
	ctx := l.t.Context()
	tx, err := l.pool.Begin(ctx)
	if err != nil {
		l.t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	var holder int
	if err := tx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&holder); err != nil {
		l.t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `LOCK TABLE episode_availability, movie_availability, item_availability IN SHARE MODE`); err != nil {
		l.t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		scan()
	}()
	// The mark is right to within the time it takes to send, so a file added
	// as soon as the scan waits could seem to be older.
	for waiting := false; !waiting; {
		select {
		case <-done:
			l.t.Fatal("the scan recorded what is available without waiting for the lock")
		default:
		}
		if err := l.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity
			WHERE application_name = current_setting('application_name') AND $1 = ANY(pg_blocking_pids(pid))
				AND query_start < clock_timestamp() - interval '250 milliseconds')`, holder).Scan(&waiting); err != nil {
			l.t.Fatal(err)
		}
	}
	meanwhile()
	if err := tx.Commit(ctx); err != nil {
		l.t.Fatal(err)
	}
	<-done
}

// The first full scan can end while titles it found still wait for a match:
// another server holds them, or a provider is down. They are back catalog
// however late they match, so nobody is told about them. A file that arrives
// after that scan is news, once, even while the scan is still being recorded.
func TestTitlesOfTheFirstScanAreNeverReleasesDB(t *testing.T) {
	pool := schemaDB(t, "first_scan_")
	for _, tc := range []struct {
		name, library string
		kind          string
		kinds         AvailabilityKinds
		match         func(l *firstScanLibrary, file string, number int)
	}{
		{"episodes", "series", EventKindEpisode, AvailabilityKinds{Episodes: true}, func(l *firstScanLibrary, file string, number int) { l.matchEpisode(file, number) }},
		{"films", "movies", EventKindMovie, AvailabilityKinds{Movies: true}, func(l *firstScanLibrary, file string, _ int) { l.matchItem(file, mediaTypeMovie) }},
		{"ebooks", "ebooks", EventKindEbook, AvailabilityKinds{Ebooks: true}, func(l *firstScanLibrary, file string, _ int) { l.matchItem(file, mediaTypeEbook) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newFirstScanLibrary(t, pool, tc.library)
			detector := NewAvailabilityDetector(NewReleaseRepository(pool))
			fullScan := func() { detector.HandleIngestCompleted(t.Context(), l.id, true, nil, tc.kinds) }
			folderScan := func() {
				detector.HandleIngestCompleted(t.Context(), l.id, false, []string{"/" + l.prefix}, tc.kinds)
			}

			firstScans := func(library string) {
				t.Helper()
				l.addFile("matched")
				l.addFile("waiting")
				tc.match(l, "matched", 1)
				l.whileRecording(fullScan, func() { l.addFile("just after") })
				tc.match(l, "waiting", 2)
				fullScan()
				if got := l.events(); got != 0 {
					t.Errorf("%s: a title of the first scan that matched after it made %d release events, want none", library, got)
				}
			}
			firstScans("a new library")

			before := l.events()
			tc.match(l, "just after", 3)
			folderScan()
			if got := l.events() - before; got != 1 {
				t.Errorf("a file added while the first scan was being recorded made %d release events, want 1", got)
			}
			before = l.events()
			l.addFile("new")
			tc.match(l, "new", 4)
			fullScan()
			fullScan()
			if got := l.events() - before; got != 1 {
				t.Errorf("a file added after the first scan made %d release events, want 1", got)
			}

			// A year later only the 14 days before a match count.
			l.exec(`UPDATE notification_library_seed_state SET seeded_at = now() - interval '1 year' WHERE library_id = $1`, l.id)
			l.exec(`UPDATE notification_content_seed_state SET seeded_at = now() - interval '1 year' WHERE library_id = $1`, l.id)
			before = l.events()
			for i, days := range []int{20, 5} {
				file := fmt.Sprintf("added %d days ago", days)
				l.addFile(file)
				l.exec(`UPDATE media_files SET created_at = now() - $2 * interval '1 day' WHERE file_path = $1`, "/"+l.prefix+"/"+file, days)
				tc.match(l, file, 5+i)
			}
			fullScan()
			if got := l.events() - before; got != 1 {
				t.Errorf("files added 20 and 5 days before their match made %d release events, want 1", got)
			}

			l.comeBack()
			firstScans("a library deleted and added again")

			// Two first scans can be recorded at once. The one that ended a
			// minute earlier counts, though its mark is written last.
			two := newFirstScanLibrary(t, pool, tc.library)
			for _, ago := range []time.Duration{0, time.Minute} {
				if err := detector.releases.MarkContentSeeded(t.Context(), two.id, tc.kind, time.Now().Add(-ago)); err != nil {
					t.Fatal(err)
				}
			}
			two.addFile("between")
			two.exec(`UPDATE media_files SET created_at = now() - interval '30 seconds' WHERE media_folder_id = $1`, two.id)
			tc.match(two, "between", 1)
			detector.HandleIngestCompleted(t.Context(), two.id, true, nil, tc.kinds)
			if got := two.events(); got != 1 {
				t.Errorf("a file added between two first scans made %d release events, want 1", got)
			}
		})
	}
}
