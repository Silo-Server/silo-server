package libraryingest

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/notifications"
	"github.com/Silo-Server/silo-server/internal/scanner"
)

// scanServer is a server that scans: its own connections and executor.
type scanServer struct {
	pool     *pgxpool.Pool
	exec     *Executor
	detector *notifications.AvailabilityDetector
	// scanned runs when a full scan is stored as done, just before what is
	// available is recorded.
	scanned func()
}

func (s *scanServer) UpdateLastScanned(ctx context.Context, id int, at time.Time) error {
	if err := catalog.NewFolderRepository(s.pool).UpdateLastScanned(ctx, id, at); err != nil {
		return err
	}
	if s.scanned != nil {
		s.scanned()
	}
	return nil
}

func (s *scanServer) LastItemChange(ctx context.Context) (int64, error) {
	return catalog.NewFolderRepository(s.pool).LastItemChange(ctx)
}

// firstScanSchema creates empty seed marks in a schema of the test's own, where
// it can make their writes fail.
func firstScanSchema(t *testing.T) (schema string) {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	admin, err := pgx.Connect(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	schema = "first_scan_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	t.Cleanup(func() {
		ctx := context.WithoutCancel(t.Context())
		_, _ = admin.Exec(ctx, "DROP SCHEMA IF EXISTS "+schema+" CASCADE")
		_ = admin.Close(ctx)
	})
	if _, err := admin.Exec(t.Context(), `
		CREATE SCHEMA `+schema+`;
		SET search_path = `+schema+`, public;
		CREATE TABLE notification_first_scans (LIKE public.notification_first_scans INCLUDING ALL);
		CREATE TABLE notification_library_seed_state (LIKE public.notification_library_seed_state INCLUDING ALL);
		CREATE TABLE notification_content_seed_state (LIKE public.notification_content_seed_state INCLUDING ALL);`); err != nil {
		t.Fatal(err)
	}
	return schema
}

func newScanServer(t *testing.T, schema, name string, conns int32) *scanServer {
	t.Helper()
	cfg, err := pgxpool.ParseConfig(os.Getenv("SILO_TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema + ",public"
	cfg.ConnConfig.RuntimeParams["application_name"] = name
	cfg.MaxConns = conns
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	s := &scanServer{pool: pool}
	s.exec = &Executor{
		scanner: &settleStubScanner{result: &scanner.ScanResult{}},
		matcher: &retryRecordingMatcher{},
		folders: s,
		now:     time.Now,
	}
	s.detector = notifications.NewAvailabilityDetector(notifications.NewReleaseRepository(pool))
	s.exec.SetAvailabilityDetector(s.detector)
	return s
}

// firstScanLibrary is a library whose files and titles the test adds as scans
// and match workers do.
type firstScanLibrary struct {
	t                      *testing.T
	pool                   *pgxpool.Pool
	folder                 *models.MediaFolder
	itemType, availability string
	prefix                 string
	titles                 int
}

func newFirstScanLibrary(t *testing.T, pool *pgxpool.Pool, libraryType, itemType, availability string) *firstScanLibrary {
	t.Helper()
	l := &firstScanLibrary{t: t, pool: pool, itemType: itemType, availability: availability, prefix: "first-scan-" + uuid.NewString()}
	l.folder = &models.MediaFolder{Type: libraryType, Name: l.prefix, Paths: []string{"/" + l.prefix}}
	if err := pool.QueryRow(t.Context(), `INSERT INTO media_folders (type, name, enabled) VALUES ($1, $2, true) RETURNING id`,
		libraryType, l.prefix).Scan(&l.folder.ID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx := context.WithoutCancel(t.Context())
		for _, table := range []string{"release_events", "episode_availability", "movie_availability", "item_availability"} {
			_, _ = pool.Exec(ctx, `DELETE FROM `+table+` WHERE library_id = $1`, l.folder.ID)
		}
		_, _ = pool.Exec(ctx, `DELETE FROM media_items WHERE content_id LIKE $1 || '%'`, l.prefix)
		_, _ = pool.Exec(ctx, `DELETE FROM media_folders WHERE id = $1`, l.folder.ID)
		// Triggers write these for every row above, deleted ones included.
		_, _ = pool.Exec(ctx, `DELETE FROM catalog_item_change_events WHERE library_id = $1`, l.folder.ID)
	})
	if itemType == "episode" {
		l.exec(`INSERT INTO media_items (content_id, type, title, genres) VALUES ($1, 'series', 'Show', '{}')`, l.prefix)
		l.exec(`INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, l.prefix, l.folder.ID)
		l.exec(`INSERT INTO seasons (content_id, series_id, season_number, poster_path) VALUES ($1 || '-s1', $1, 1, '')`, l.prefix)
	}
	return l
}

func (l *firstScanLibrary) exec(query string, args ...any) {
	l.t.Helper()
	if _, err := l.pool.Exec(l.t.Context(), query, args...); err != nil {
		l.t.Fatal(err)
	}
}

// addFile is a scan finding a file, daysAgo days ago.
func (l *firstScanLibrary) addFile(name string, daysAgo int) {
	l.t.Helper()
	l.exec(`INSERT INTO media_files (media_folder_id, file_path, file_size, created_at) VALUES ($1, $2, 1024, now() - $3 * interval '1 day')`,
		l.folder.ID, "/"+l.prefix+"/"+name, daysAgo)
}

// match is a match worker linking a file to a title.
func (l *firstScanLibrary) match(name string) {
	l.t.Helper()
	l.titles++
	id, path := l.prefix+"-"+name, "/"+l.prefix+"/"+name
	if l.itemType != "episode" {
		l.exec(`INSERT INTO media_items (content_id, type, title, genres) VALUES ($1, $2, 'Title', '{}')`, id, l.itemType)
		l.exec(`UPDATE media_files SET content_id = $1 WHERE file_path = $2`, id, path)
		l.exec(`INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, id, l.folder.ID)
		return
	}
	l.exec(`INSERT INTO episodes (content_id, series_id, season_id, season_number, episode_number, title, still_path) VALUES ($1, $2, $2 || '-s1', 1, $3, 'Episode', '')`,
		id, l.prefix, l.titles)
	l.exec(`WITH linked AS (
			UPDATE media_files SET content_id = $1, episode_id = $2 WHERE file_path = $3 RETURNING media_folder_id, created_at
		)
		INSERT INTO episode_libraries (episode_id, media_folder_id, first_seen_at) SELECT $2, media_folder_id, created_at FROM linked`,
		l.prefix, id, path)
}

// scan runs a scan on a server and returns a function that waits until what is
// available has been recorded. It waits for a title that is too old to be news.
func (l *firstScanLibrary) scan(s *scanServer, full bool) (recorded func()) {
	l.t.Helper()
	old := "old-" + uuid.NewString()
	l.addFile(old, 20)
	l.match(old)
	var err error
	if full {
		_, err = s.exec.IngestFolder(l.t.Context(), l.folder)
	} else {
		_, err = s.exec.IngestSubtree(l.t.Context(), l.folder, l.folder.Paths[0])
	}
	if err != nil {
		l.t.Fatal(err)
	}
	column := "item_id"
	if l.itemType == "episode" {
		column = "episode_id"
	}
	return func() {
		l.t.Helper()
		deadline := time.After(20 * time.Second)
		for {
			var done bool
			if err := l.pool.QueryRow(l.t.Context(), `SELECT EXISTS (SELECT 1 FROM `+l.availability+` WHERE library_id = $1 AND `+column+` = $2)`,
				l.folder.ID, l.prefix+"-"+old).Scan(&done); err != nil {
				l.t.Fatal(err)
			}
			if done {
				return
			}
			select {
			case <-deadline:
				l.t.Fatal("a scan's titles were not recorded")
			case <-time.After(5 * time.Millisecond):
			}
		}
	}
}

// startFullScan is scan in the background. The channel gives what scan returns,
// or is closed when the scan failed the test.
func (l *firstScanLibrary) startFullScan(s *scanServer) <-chan func() {
	recorded := make(chan func(), 1)
	go func() {
		defer close(recorded)
		recorded <- l.scan(s, true)
	}()
	return recorded
}

func (l *firstScanLibrary) waitFor(recorded <-chan func()) func() {
	l.t.Helper()
	wait, ok := <-recorded
	if !ok {
		l.t.FailNow()
	}
	return wait
}

// waitUntil polls a query that returns a boolean.
func (l *firstScanLibrary) waitUntil(query string, args ...any) {
	l.t.Helper()
	deadline := time.After(20 * time.Second)
	for {
		var done bool
		if err := l.pool.QueryRow(l.t.Context(), query, args...).Scan(&done); err != nil {
			l.t.Fatal(err)
		}
		if done {
			return
		}
		select {
		case <-deadline:
			l.t.Fatalf("still false: %s", query)
		case <-time.After(5 * time.Millisecond):
		}
	}
}

const blockedBySQL = `SELECT coalesce(min(pid), 0) FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid))`

// waitForBlocked waits for a connection that waits for the holder's lock.
func (l *firstScanLibrary) waitForBlocked(holder int) (pid int) {
	l.t.Helper()
	l.waitUntil(`SELECT (`+blockedBySQL+`) > 0`, holder)
	if err := l.pool.QueryRow(l.t.Context(), blockedBySQL, holder).Scan(&pid); err != nil {
		l.t.Fatal(err)
	}
	return pid
}

// waitForBlockedOr waits until a scan is recorded or waits for the holder's
// lock, and returns a function that waits for the rest of the scan.
func (l *firstScanLibrary) waitForBlockedOr(holder int, recorded <-chan func()) func() {
	l.t.Helper()
	deadline := time.After(20 * time.Second)
	for {
		select {
		case wait, ok := <-recorded:
			if !ok {
				l.t.FailNow()
			}
			wait()
			return func() {}
		case <-deadline:
			l.t.Fatal("the second scan neither finished nor waited")
		case <-time.After(5 * time.Millisecond):
		}
		var pid int
		if err := l.pool.QueryRow(l.t.Context(), blockedBySQL, holder).Scan(&pid); err != nil {
			l.t.Fatal(err)
		}
		if pid > 0 {
			return func() { l.waitFor(recorded)() }
		}
	}
}

// expect checks which titles have been announced. Next Up and Returning Shows
// read an episode's released_at instead, so both must agree.
func (l *firstScanLibrary) expect(after string, want ...string) {
	l.t.Helper()
	var got, released string
	if err := l.pool.QueryRow(l.t.Context(), `
		SELECT coalesce(string_agg(replace(coalesce(nullif(item_id, ''), episode_id), $2 || '-', ''), ',' ORDER BY coalesce(nullif(item_id, ''), episode_id)), ''),
		       (SELECT coalesce(string_agg(replace(episode_id, $2 || '-', ''), ',' ORDER BY episode_id), '') FROM episode_availability WHERE library_id = $1 AND released_at IS NOT NULL)
		FROM release_events WHERE library_id = $1`, l.folder.ID, l.prefix).Scan(&got, &released); err != nil {
		l.t.Fatal(err)
	}
	if got != strings.Join(want, ",") {
		l.t.Errorf("%s: announced %q, want %q", after, got, strings.Join(want, ","))
	}
	if l.itemType == "episode" && released != got {
		l.t.Errorf("%s: %q are marked released, but %q were announced", after, released, got)
	}
}

// A library's first full scan can end while titles it found still wait for a
// match: another server holds them, or a provider is down. They are back catalog
// however late they match, so nobody is told about them. A file that arrives
// after that scan is news, once, whatever happens to the scan's own record.
func TestOnlyTitlesAddedAfterTheFirstScanAreReleasesDB(t *testing.T) {
	schema := firstScanSchema(t)
	server := newScanServer(t, schema, "second", 4)
	for _, kind := range []struct{ library, itemType, availability, seedTable string }{
		{"series", "episode", "episode_availability", "notification_library_seed_state"},
		{"movies", "movie", "movie_availability", "notification_content_seed_state"},
		{"audiobooks", "audiobook", "item_availability", "notification_content_seed_state"},
		{"ebooks", "ebook", "item_availability", "notification_content_seed_state"},
	} {
		newLibrary := func(t *testing.T) *firstScanLibrary {
			t.Helper()
			l := newFirstScanLibrary(t, server.pool, kind.library, kind.itemType, kind.availability)
			l.addFile("waiting", 0)
			return l
		}

		t.Run(kind.library+"/late matches", func(t *testing.T) {
			l := newLibrary(t)
			l.addFile("removed", 0)
			l.match("removed")
			l.exec(`UPDATE media_files SET missing_since = now() WHERE file_path = $1`, "/"+l.prefix+"/removed")
			l.scan(server, true)()
			l.match("waiting")
			l.scan(server, true)()
			l.expect("the first scan's titles")
			l.addFile("a", 0)
			l.scan(server, true)()
			l.match("a")
			l.scan(server, false)()
			l.scan(server, true)()
			l.expect("a new file", "a")

			// A year later only the 14 days before a match count.
			l.exec(`UPDATE notification_first_scans SET ended_at = now() - interval '1 year' WHERE library_id = $1`, l.folder.ID)
			l.addFile("b", 5)
			l.addFile("c", 15)
			l.match("b")
			l.match("c")
			l.scan(server, true)()
			l.expect("files added 5 and 15 days before their match", "a", "b")
		})

		// The first scan is done, but its server has not looked at the library
		// yet when another server finishes the next one.
		t.Run(kind.library+"/overlapping scans", func(t *testing.T) {
			l := newLibrary(t)
			slow := newScanServer(t, schema, "first", 1)
			var busy *pgxpool.Conn
			slow.scanned = func() {
				var err error
				if busy, err = slow.pool.Acquire(t.Context()); err != nil {
					t.Error(err)
					return
				}
				t.Cleanup(busy.Release)
			}
			firstRecorded := l.scan(slow, true)
			l.addFile("a", 0)
			l.addFile("b", 0)
			l.match("b")
			l.scan(server, true)()
			busy.Release()
			firstRecorded()
			l.match("a")
			l.match("waiting")
			l.scan(server, true)()
			l.expect("overlapping first scans", "a", "b")
		})

		t.Run(kind.library+"/failed write", func(t *testing.T) {
			l := newLibrary(t)
			l.exec(`CREATE SEQUENCE seed_writes`)
			l.exec(`CREATE FUNCTION fail_first_seed_write() RETURNS trigger LANGUAGE plpgsql AS $$
				BEGIN
					IF nextval('seed_writes') = 1 THEN RAISE EXCEPTION 'write failed'; END IF;
					RETURN NEW;
				END $$`)
			for _, table := range []string{"notification_first_scans", kind.seedTable} {
				l.exec(`CREATE TRIGGER fail_first BEFORE INSERT ON ` + table + ` FOR EACH ROW EXECUTE FUNCTION fail_first_seed_write()`)
			}
			t.Cleanup(func() {
				if _, err := l.pool.Exec(context.WithoutCancel(t.Context()), `DROP FUNCTION fail_first_seed_write CASCADE; DROP SEQUENCE seed_writes`); err != nil {
					t.Error(err)
				}
			})
			l.scan(server, true)()
			l.addFile("a", 0)
			l.scan(server, true)()
			l.match("a")
			l.match("waiting")
			l.scan(server, true)()
			l.expect("a write that failed once", "a")
		})

		// Another server scans a folder while the first full scan is still
		// storing its end.
		t.Run(kind.library+"/files during the write", func(t *testing.T) {
			l := newLibrary(t)
			held, err := l.pool.Begin(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = held.Rollback(context.WithoutCancel(t.Context())) })
			var holder int
			if err := held.QueryRow(t.Context(), `SELECT pg_backend_pid()`).Scan(&holder); err != nil {
				t.Fatal(err)
			}
			if _, err := held.Exec(t.Context(), `LOCK TABLE notification_first_scans IN SHARE MODE`); err != nil {
				t.Fatal(err)
			}
			recorded := l.startFullScan(newScanServer(t, schema, "first", 1))
			l.waitForBlocked(holder)
			l.addFile("a", 0)
			l.addFile("b", 0)
			l.match("b")
			kinds := notifications.AvailabilityKinds{
				Episodes: kind.itemType == "episode", Movies: kind.itemType == "movie",
				Audiobooks: kind.itemType == "audiobook", Ebooks: kind.itemType == "ebook",
			}
			server.detector.HandleIngestCompleted(t.Context(), l.folder.ID, false, l.folder.Paths, kinds)
			if err := held.Commit(t.Context()); err != nil {
				t.Fatal(err)
			}
			l.waitFor(recorded)()
			l.match("a")
			l.match("waiting")
			l.scan(server, true)()
			l.expect("files added while the first scan was being stored", "a", "b")
		})

		// Two servers can finish first scans at once, when a run is given to
		// another server. The one that ended first is held up storing its end.
		t.Run(kind.library+"/later end stored first", func(t *testing.T) {
			l := newLibrary(t)
			l.exec(`CREATE FUNCTION hold_first_server() RETURNS trigger LANGUAGE plpgsql AS $$
				BEGIN
					IF current_setting('application_name') = 'first' THEN PERFORM pg_advisory_xact_lock(7410, NEW.library_id); END IF;
					RETURN NEW;
				END $$`)
			l.exec(`CREATE TRIGGER hold_first BEFORE INSERT ON notification_first_scans FOR EACH ROW EXECUTE FUNCTION hold_first_server()`)
			held, err := l.pool.Begin(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				ctx := context.WithoutCancel(t.Context())
				_ = held.Rollback(ctx)
				if _, err := l.pool.Exec(ctx, `DROP FUNCTION hold_first_server CASCADE`); err != nil {
					t.Error(err)
				}
			})
			var holder int
			if err := held.QueryRow(t.Context(), `SELECT pg_backend_pid() FROM pg_advisory_xact_lock(7410, $1)`, l.folder.ID).Scan(&holder); err != nil {
				t.Fatal(err)
			}
			firstRecorded := l.startFullScan(newScanServer(t, schema, "first", 1))
			first := l.waitForBlocked(holder)
			l.addFile("a", 0)
			l.addFile("b", 0)
			l.match("b")
			secondRecorded := l.startFullScan(server)
			// The second server either waits for the first or gets ahead of it.
			wait := l.waitForBlockedOr(first, secondRecorded)
			if err := held.Commit(t.Context()); err != nil {
				t.Fatal(err)
			}
			wait()
			l.waitFor(firstRecorded)()
			l.match("a")
			l.match("waiting")
			l.scan(server, true)()
			l.expect("a first scan that stored its end last", "a", "b")
		})

		// The same when the first server's writes fail until the second is done.
		t.Run(kind.library+"/later end stored during retries", func(t *testing.T) {
			l := newLibrary(t)
			l.exec(`CREATE TABLE first_server_recovered ()`)
			l.exec(`CREATE SEQUENCE first_server_failures`)
			l.exec(`CREATE FUNCTION fail_first_server() RETURNS trigger LANGUAGE plpgsql AS $$
				BEGIN
					IF current_setting('application_name') = 'first' AND to_regclass('first_server_recovered') IS NOT NULL THEN
						PERFORM nextval('first_server_failures');
						RAISE EXCEPTION 'write failed';
					END IF;
					RETURN NEW;
				END $$`)
			l.exec(`CREATE TRIGGER fail_first BEFORE INSERT ON notification_first_scans FOR EACH ROW EXECUTE FUNCTION fail_first_server()`)
			t.Cleanup(func() {
				if _, err := l.pool.Exec(context.WithoutCancel(t.Context()), `DROP FUNCTION fail_first_server CASCADE; DROP SEQUENCE first_server_failures; DROP TABLE IF EXISTS first_server_recovered`); err != nil {
					t.Error(err)
				}
			})
			firstRecorded := l.startFullScan(newScanServer(t, schema, "first", 1))
			l.waitUntil(`SELECT is_called FROM first_server_failures`)
			l.addFile("a", 0)
			l.addFile("b", 0)
			l.match("b")
			// The second server's titles are held up before they are committed.
			l.exec(`CREATE FUNCTION hold_second_server() RETURNS trigger LANGUAGE plpgsql AS $$
				BEGIN
					IF current_setting('application_name') = 'second' THEN PERFORM pg_advisory_xact_lock(7410, NEW.library_id); END IF;
					RETURN NULL;
				END $$`)
			l.exec(`CREATE CONSTRAINT TRIGGER hold_second AFTER INSERT ON ` + kind.availability + ` DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION hold_second_server()`)
			held, err := l.pool.Begin(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				ctx := context.WithoutCancel(t.Context())
				_ = held.Rollback(ctx)
				if _, err := l.pool.Exec(ctx, `DROP FUNCTION IF EXISTS hold_second_server CASCADE`); err != nil {
					t.Error(err)
				}
			})
			var holder int
			if err := held.QueryRow(t.Context(), `SELECT pg_backend_pid() FROM pg_advisory_xact_lock(7410, $1)`, l.folder.ID).Scan(&holder); err != nil {
				t.Fatal(err)
			}
			secondRecorded := l.scan(server, true)
			second := l.waitForBlocked(holder)
			l.exec(`DROP TABLE first_server_recovered`)
			// The first server has to wait for those titles before it goes on.
			l.waitForBlocked(second)
			if err := held.Commit(t.Context()); err != nil {
				t.Fatal(err)
			}
			secondRecorded()
			l.waitFor(firstRecorded)()
			l.match("a")
			l.match("waiting")
			l.scan(server, true)()
			l.expect("a first scan that stored its end on a retry", "a", "b")
		})

		// The second server is done, old seed mark included, before the first
		// lowers the end. The first then stops before it records anything.
		t.Run(kind.library+"/end lowered before a restart", func(t *testing.T) {
			l := newLibrary(t)
			ended := time.Now().Add(-time.Minute)
			l.addFile("a", 0)
			l.match("a")
			l.addFile("replaced", 1)
			l.match("replaced")
			l.scan(server, true)()
			l.waitUntil(`SELECT EXISTS (SELECT 1 FROM `+kind.seedTable+` WHERE library_id = $1)`, l.folder.ID)
			// A newer copy takes the place of an old title's file.
			l.exec(`INSERT INTO media_files (media_folder_id, file_path, file_size, content_id, episode_id)
				SELECT media_folder_id, file_path || '.new', 1024, content_id, episode_id FROM media_files WHERE file_path = $1`, l.folder.Paths[0]+"/replaced")
			l.exec(`UPDATE media_files SET missing_since = now() WHERE file_path = $1`, l.folder.Paths[0]+"/replaced")
			l.exec(`UPDATE media_files SET created_at = now() - interval '1 hour' WHERE file_path = $1`, l.folder.Paths[0]+"/waiting")
			if err := notifications.NewReleaseRepository(server.pool).MarkFirstScanEnded(t.Context(), l.folder.ID, []string{kind.itemType}, &ended); err != nil {
				t.Fatal(err)
			}
			l.match("waiting")
			l.scan(server, true)()
			l.scan(server, true)()
			l.expect("a restart after the end was lowered", "a")
		})

		t.Run(kind.library+"/clock set back", func(t *testing.T) {
			l := newLibrary(t)
			l.scan(server, true)()
			l.exec(`UPDATE notification_first_scans SET ended_at = now() + interval '1 hour' WHERE library_id = $1`, l.folder.ID)
			l.scan(server, true)()
			var ended time.Time
			if err := notifications.NewReleaseRepository(server.pool).MarkFirstScanEnded(t.Context(), l.folder.ID, []string{kind.itemType}, &ended); err != nil {
				t.Fatal(err)
			}
			if !ended.IsZero() {
				t.Error("a retry of a later scan could lower the end")
			}
			l.match("waiting")
			l.addFile("a", 0)
			l.match("a")
			l.scan(server, true)()
			l.expect("a scan after the clock was set back")
		})

		// Older builds marked a library after recording it, up to two minutes
		// after the scan ended.
		t.Run(kind.library+"/marked by an older build", func(t *testing.T) {
			l := newFirstScanLibrary(t, server.pool, kind.library, kind.itemType, kind.availability)
			columns, values := "library_id, seeded_at", "$1, now() - interval '3 days'"
			if kind.itemType != "episode" {
				columns, values = columns+", kind", fmt.Sprintf("%s, '%s'", values, kind.itemType)
			}
			l.exec(`INSERT INTO `+kind.seedTable+` (`+columns+`) VALUES (`+values+`)`, l.folder.ID)
			l.addFile("a", 4)
			l.match("a")
			l.scan(server, true)()
			l.expect("an upgrade", "a")
		})

		// The same without that mark: the startup task has not reached the library.
		t.Run(kind.library+"/scanned but not marked by an older build", func(t *testing.T) {
			l := newFirstScanLibrary(t, server.pool, kind.library, kind.itemType, kind.availability)
			l.exec(`UPDATE media_folders SET last_scanned_at = now() - interval '60 days' WHERE id = $1`, l.folder.ID)
			l.addFile("known", 1)
			l.match("known")
			l.addFile("a", 1)
			l.scan(server, true)()
			l.match("a")
			l.scan(server, true)()
			l.expect("an upgrade", "a")
		})
	}
}
