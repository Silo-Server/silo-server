package catalog

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// TestFacetSnapshotMatchesLiveFacetsDB pins that a facet snapshot answers
// every filter list it serves exactly as the live query does, across library
// scopes, item types, file access and quality ceilings, including the first
// 1,000 studios of a scope holding more, whose mixed case and punctuation
// order differently by byte and by the database's collation.
func TestFacetSnapshotMatchesLiveFacetsDB(t *testing.T) {
	pool := newBatchEquivTestPool(t)
	ctx := t.Context()
	movies, movies2, tv := seedFacetSnapshotLibraries(t, pool)

	snapshots := NewFacetSnapshots(pool)
	pass := buildFacetSnapshots(t, snapshots)
	for _, id := range []int{movies, movies2, tv} {
		if !slices.Contains(pass.built, id) {
			t.Fatalf("library %d not built: built %v, failed %v", id, pass.built, pass.failed)
		}
	}
	cappedStudios := false
	for _, libraryID := range []int{0, movies, tv} {
		for _, libraryIDs := range [][]int{nil, {movies}, {movies, movies2}, {movies2, tv}} {
			for _, itemType := range []string{"", "movie", "movie,series"} {
				for _, fa := range []struct {
					scope   bool
					quality string
				}{{false, ""}, {true, ""}, {true, "1080p"}, {true, "4K"}} {
					filters := BrowseFilters{
						Type: itemType, LibraryID: libraryID, LibraryIDs: libraryIDs,
						ScopeFacetFilesToAccess: fa.scope, MaxPlaybackQuality: fa.quality,
					}
					if compareFacetSnapshotWithLive(t, pool, snapshots, filters) {
						cappedStudios = true
					}
				}
			}
		}
	}
	if !cappedStudios {
		t.Error("no scope reached the studio cap")
	}

	// A repository with the snapshots answers from them.
	served, err := NewBrowseRepository(nil).WithFacetSnapshots(snapshots).ListStudios(ctx, BrowseFilters{LibraryID: movies2})
	if err != nil || len(served) != 602 {
		t.Fatalf("repository with snapshots: %d studios, err %v; want 602", len(served), err)
	}

	// A change to Movies 2 also rebuilds Movies, which shares a title with
	// it and holds a file stored in it.
	dependents, err := facetSnapshotDependentLibraryIDs(ctx, pool, []int{movies2})
	if err != nil || !slices.Equal(dependents, []int{movies}) {
		t.Fatalf("libraries depending on Movies 2: %v, err %v; want [%d]", dependents, err, movies)
	}
	// Once a scan removed the file and the title that linked them, Movies'
	// snapshot still holds the file, so Movies is rebuilt.
	batchEquivExec(t, pool, `DELETE FROM media_item_libraries WHERE media_folder_id = $1
		AND content_id IN (SELECT content_id FROM media_item_libraries WHERE media_folder_id = $2)`, movies, movies2)
	batchEquivExec(t, pool, `DELETE FROM media_files WHERE media_folder_id = $2
		AND content_id IN (SELECT content_id FROM media_item_libraries WHERE media_folder_id = $1)`, movies, movies2)
	dependents, err = facetSnapshotDependentLibraryIDs(ctx, pool, []int{movies2})
	if err != nil || !slices.Equal(dependents, []int{movies}) {
		t.Fatalf("libraries holding files of Movies 2: %v, err %v; want [%d]", dependents, err, movies)
	}
}

// TestFacetSnapshotSchedulingDB pins when a library is rebuilt: not before
// facetSnapshotDelay after a change, then with the libraries depending on it,
// and from marks a restarted server finds in the database. A library without a
// snapshot, or with one past facetSnapshotMaxAge, sends its lists to the live
// query until it is built.
func TestFacetSnapshotSchedulingDB(t *testing.T) {
	pool := newBatchEquivTestPool(t)
	ctx := t.Context()
	movies, movies2, tv := seedFacetSnapshotLibraries(t, pool)
	seeded := []int{movies, movies2, tv}
	first := NewFacetSnapshots(pool)
	buildFacetSnapshots(t, first)
	if pass := buildFacetSnapshots(t, first); containsAny(pass.built, seeded) {
		t.Fatalf("rebuilt fresh snapshots: %v", pass.built)
	}

	// A scan's change waits facetSnapshotDelay.
	first.LibraryChanged(movies2)
	if err := first.recordChanges(ctx); err != nil {
		t.Fatal(err)
	}
	if pass := buildFacetSnapshots(t, first); containsAny(pass.built, seeded) {
		t.Fatalf("rebuilt before the delay: %v", pass.built)
	}
	// A restarted server finds the change, and rebuilds the library and
	// Movies, which depends on it, once the delay has passed.
	batchEquivExec(t, pool, `UPDATE catalog_facet_snapshots SET changed_at = changed_at - $2::interval WHERE media_folder_id = $1`,
		movies2, facetSnapshotDelay)
	restarted := NewFacetSnapshots(pool)
	pass := buildFacetSnapshots(t, restarted)
	if !slices.Contains(pass.built, movies) || !slices.Contains(pass.built, movies2) || slices.Contains(pass.built, tv) {
		t.Fatalf("after the delay built %v; want Movies and Movies 2 only", pass.built)
	}
	if changedAt := facetSnapshotChangedAt(t, pool, movies2); changedAt != nil {
		t.Fatalf("change still marked after the rebuild: %v", changedAt)
	}

	// Movies is due and shares a title with Movies 2. Movies 2 also has
	// its own newer scan. Rebuilding it for Movies must not consume that
	// scan before it can refresh the other libraries it affects.
	batchEquivExec(t, pool, `UPDATE catalog_facet_snapshots
		SET changed_at = now() - $2::interval WHERE media_folder_id = $1`, movies, facetSnapshotDelay)
	restarted.LibraryChanged(movies2)
	if err := restarted.recordChanges(ctx); err != nil {
		t.Fatal(err)
	}
	if pass := buildFacetSnapshots(t, restarted); !slices.Contains(pass.built, movies2) || facetSnapshotChangedAt(t, pool, movies2) == nil {
		t.Fatalf("dependent build lost the newer scan: built %v", pass.built)
	}

	// Simulate a restart after queueing work, then an edit after the
	// queue was claimed. The build must leave the new event intact.
	restarted.ItemChanged(facetSnapshotSeedID(t, pool, tv))
	if err := restarted.recordChanges(ctx); err != nil || facetSnapshotChangedAt(t, pool, tv) == nil {
		t.Fatalf("edit was not recorded: %v", err)
	}
	batchEquivExec(t, pool, `UPDATE catalog_facet_snapshots SET changed_at = changed_at - $2::interval WHERE media_folder_id = $1`, tv, facetSnapshotDelay)
	if err := pool.AcquireFunc(ctx, func(conn *pgxpool.Conn) error {
		return queueFacetSnapshotChanges(ctx, conn)
	}); err != nil {
		t.Fatal(err)
	}
	restarted = NewFacetSnapshots(pool)
	restarted.ItemChanged(facetSnapshotSeedID(t, pool, tv))
	if err := restarted.recordChanges(ctx); err != nil {
		t.Fatal(err)
	}
	if pass := buildFacetSnapshots(t, restarted); !slices.Contains(pass.built, tv) || facetSnapshotChangedAt(t, pool, tv) == nil {
		t.Fatalf("queued build or later edit was lost: built %v", pass.built)
	}

	// A library without a snapshot, or with one past facetSnapshotMaxAge, is
	// read live until it is built, and so is a list over every library.
	batchEquivExec(t, pool, `DELETE FROM catalog_facet_snapshots WHERE media_folder_id = $1`, tv)
	batchEquivExec(t, pool, `UPDATE catalog_facet_snapshots SET built_at = now() - $2::interval WHERE media_folder_id = $1`,
		movies2, facetSnapshotMaxAge)
	for _, filters := range []BrowseFilters{{}, {LibraryID: tv}, {LibraryIDs: []int{movies, tv}}, {LibraryID: movies2}, {LibraryID: -1}} {
		if _, served, err := restarted.columnValues(ctx, columnGenres, filters, mediaItemsBaseRelation, ""); err != nil || served {
			t.Errorf("%+v: served %t, err %v; want the live query", filters, served, err)
		}
	}
	if _, served, err := restarted.columnValues(ctx, columnGenres, BrowseFilters{LibraryID: movies}, mediaItemsBaseRelation, ""); err != nil || !served {
		t.Errorf("Movies: served %t, err %v", served, err)
	}
	// A library outside the viewer's allowance holds nothing.
	if values, served, err := restarted.columnValues(ctx, columnGenres, BrowseFilters{LibraryID: tv, LibraryIDs: []int{movies}}, mediaItemsBaseRelation, ""); err != nil || !served || len(values) != 0 {
		t.Errorf("library outside the allowance: %q, served %t, err %v", values, served, err)
	}
	pass = buildFacetSnapshots(t, restarted)
	if !slices.Contains(pass.built, tv) || !slices.Contains(pass.built, movies2) {
		t.Fatalf("missing and old snapshots not rebuilt: %v", pass.built)
	}
	compareFacetSnapshotWithLive(t, pool, restarted, BrowseFilters{})
}

// TestFacetSnapshotFailedLibraryDB pins that a library whose build fails
// keeps its last snapshot and waits facetSnapshotRetry, while the others are
// built, and that a build past its statement timeout leaves the session
// holding the build lock usable for the next library.
func TestFacetSnapshotFailedLibraryDB(t *testing.T) {
	pool := newBatchEquivTestPool(t)
	ctx := t.Context()
	movies, movies2, tv := seedFacetSnapshotLibraries(t, pool)
	snapshots := NewFacetSnapshots(pool)
	buildFacetSnapshots(t, snapshots)

	// A file whose external subtitles are an object, not a list, fails TV's
	// build query.
	contentID := facetSnapshotSeedID(t, pool, tv)
	batchEquivExec(t, pool, `INSERT INTO media_files (content_id, media_folder_id, file_path, resolution, external_subtitles)
		VALUES ($1, $2, $3, '720p', '{"language":"eng"}'::jsonb)`, contentID, tv, "/"+contentID+"/broken.mkv")
	batchEquivExec(t, pool, `UPDATE catalog_facet_snapshots SET built_at = built_at - $1::interval WHERE media_folder_id = ANY($2)`,
		facetSnapshotInterval, []int{movies, movies2, tv})
	pass := buildFacetSnapshots(t, snapshots)
	if _, failed := pass.failed[tv]; !failed || !slices.Contains(pass.built, movies) || !slices.Contains(pass.built, movies2) {
		t.Fatalf("built %v, failed %v; want TV failed and the movie libraries built", pass.built, pass.failed)
	}
	var status, lastError string
	if err := pool.QueryRow(ctx, `SELECT last_status, last_error FROM catalog_facet_snapshots WHERE media_folder_id = $1`, tv).Scan(&status, &lastError); err != nil {
		t.Fatal(err)
	}
	if status != "error" || lastError == "" {
		t.Fatalf("TV state %q %q; want the error recorded", status, lastError)
	}
	// TV keeps the snapshot it had.
	genres, served, err := snapshots.columnValues(ctx, columnGenres, BrowseFilters{LibraryID: tv}, mediaItemsBaseRelation, "")
	if err != nil || !served || !slices.Equal(genres, []string{"Drama", "Sci-Fi"}) {
		t.Fatalf("TV after a failed build: %q, served %t, err %v", genres, served, err)
	}
	// A scan in a library sharing a title with TV cannot shorten its retry.
	batchEquivExec(t, pool, `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`,
		facetSnapshotSeedID(t, pool, movies), tv)
	batchEquivExec(t, pool, `UPDATE catalog_facet_snapshots
		SET changed_at = now() - $2::interval WHERE media_folder_id = $1`, movies, facetSnapshotDelay)
	// It waits facetSnapshotRetry, then is tried again.
	if pass := buildFacetSnapshots(t, snapshots); slices.Contains(pass.built, tv) || pass.failed[tv] != nil {
		t.Fatalf("retried before facetSnapshotRetry: built %v, failed %v", pass.built, pass.failed)
	}
	batchEquivExec(t, pool, `DELETE FROM media_files WHERE file_path = $1`, "/"+contentID+"/broken.mkv")
	batchEquivExec(t, pool, `UPDATE catalog_facet_snapshots SET last_attempt_at = last_attempt_at - $2::interval WHERE media_folder_id = $1`,
		tv, facetSnapshotRetry)
	if pass := buildFacetSnapshots(t, snapshots); !slices.Contains(pass.built, tv) {
		t.Fatalf("not retried after facetSnapshotRetry: built %v, failed %v", pass.built, pass.failed)
	}

	// A statement timeout fails each library, and the pass records every
	// failure on the session that holds the lock.
	locker, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = locker.Rollback(context.WithoutCancel(ctx)) }()
	if _, err := locker.Exec(ctx, `LOCK TABLE catalog_facet_snapshot_columns IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	snapshots.statementTimeout = 200 * time.Millisecond
	batchEquivExec(t, pool, `UPDATE catalog_facet_snapshots SET built_at = built_at - $1::interval WHERE media_folder_id = ANY($2)`,
		facetSnapshotInterval, []int{movies, movies2})
	pass = buildFacetSnapshots(t, snapshots)
	for _, id := range []int{movies, movies2} {
		var pgErr *pgconn.PgError
		if !errors.As(pass.failed[id], &pgErr) || pgErr.Code != "57014" {
			t.Fatalf("library %d: %v; want a statement timeout", id, pass.failed[id])
		}
	}
	if err := locker.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
}

// TestFacetSnapshotLibraryDeletionDB pins that deleting a library deletes its
// snapshot and the file values other libraries hold from its files, so their
// lists match the live query without a rebuild.
func TestFacetSnapshotLibraryDeletionDB(t *testing.T) {
	pool := newBatchEquivTestPool(t)
	ctx := t.Context()
	movies, movies2, tv := seedFacetSnapshotLibraries(t, pool)
	snapshots := NewFacetSnapshots(pool)
	buildFacetSnapshots(t, snapshots)

	batchEquivExec(t, pool, `DELETE FROM media_folders WHERE id = $1`, movies2)
	var left int
	if err := pool.QueryRow(ctx, `
		SELECT (SELECT COUNT(*) FROM catalog_facet_snapshots WHERE media_folder_id = $1)
		     + (SELECT COUNT(*) FROM catalog_facet_snapshot_columns WHERE media_folder_id = $1)
		     + (SELECT COUNT(*) FROM catalog_facet_snapshot_files WHERE media_folder_id = $1 OR storage_folder_id = $1)`,
		movies2).Scan(&left); err != nil {
		t.Fatal(err)
	}
	if left != 0 {
		t.Fatalf("%d snapshot rows still name the deleted library", left)
	}
	for _, filters := range []BrowseFilters{{}, {LibraryID: movies}, {LibraryIDs: []int{movies, tv}}} {
		compareFacetSnapshotWithLive(t, pool, snapshots, filters)
	}
}

// A library deleted while the queue waits for it, as a dependent of a changed
// library, is skipped: the pass still builds the changed library.
func TestFacetSnapshotDependentDeletedDuringQueueDB(t *testing.T) {
	pool := newBatchEquivTestPool(t)
	ctx := t.Context()
	movies, movies2, _ := seedFacetSnapshotLibraries(t, pool)
	snapshots := NewFacetSnapshots(pool)
	buildFacetSnapshots(t, snapshots)

	// Movies holds a file stored in Movies 2, so a change to Movies 2 queues it.
	batchEquivExec(t, pool, `UPDATE catalog_facet_snapshots SET changed_at = now() - $2::interval WHERE media_folder_id = $1`,
		movies2, facetSnapshotDelay)
	deleter, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = deleter.Rollback(context.WithoutCancel(ctx)) }()
	if _, err := deleter.Exec(ctx, `DELETE FROM media_folders WHERE id = $1`, movies); err != nil {
		t.Fatal(err)
	}
	type result struct {
		pass facetSnapshotPass
		err  error
	}
	done := make(chan result, 1)
	go func() {
		pass, err := snapshots.buildDue(ctx)
		done <- result{pass, err}
	}()
	// Commit the delete once the pass waits for its locks.
	deadline := time.Now().Add(10 * time.Second)
	for waiting := false; !waiting; {
		if time.Now().After(deadline) {
			t.Fatal("the build pass never waited for the deleted library")
		}
		if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock' AND query LIKE '%catalog_facet_snapshots%')`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
	}
	if err := deleter.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	got := <-done
	if got.err != nil || !slices.Contains(got.pass.built, movies2) {
		t.Fatalf("built %v, failed %v, err %v; want Movies 2 built", got.pass.built, got.pass.failed, got.err)
	}
}

// During shutdown there is no worker left to retry a buffered edit. Release
// the builder's row lock as soon as PostgreSQL reports the first lock timeout.
func TestFacetSnapshotFlushDB(t *testing.T) {
	pool := newBatchEquivTestPool(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, _, tv := seedFacetSnapshotLibraries(t, pool)
	contentID := facetSnapshotSeedID(t, pool, tv)
	batchEquivExec(t, pool, `INSERT INTO catalog_facet_snapshots (media_folder_id) VALUES ($1)`, tv)
	builder, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = builder.Rollback(context.WithoutCancel(ctx)) }()
	if _, err := builder.Exec(ctx, `SELECT 1 FROM catalog_facet_snapshots WHERE media_folder_id = $1 FOR UPDATE`, tv); err != nil {
		t.Fatal(err)
	}
	cfg := pool.Config()
	cfg.ConnConfig.OnPgError = func(_ *pgconn.PgConn, err *pgconn.PgError) bool {
		if isLockNotAvailable(err) {
			if err := builder.Rollback(ctx); err != nil {
				t.Errorf("release lock: %v", err)
			}
		}
		return err.Severity != "FATAL"
	}
	recorder, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer recorder.Close()
	snapshots := NewFacetSnapshots(recorder)
	snapshots.ItemChanged(contentID)
	if err := snapshots.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if facetSnapshotChangedAt(t, pool, tv) == nil {
		t.Fatal("shutdown lost the edit after the builder released its lock")
	}
}

// TestFacetSnapshotRunDB runs the scheduler while scans and edits mark
// libraries, for the race detector, and pins that Run builds missing
// snapshots and records the marks.
func TestFacetSnapshotRunDB(t *testing.T) {
	pool := newBatchEquivTestPool(t)
	movies, movies2, tv := seedFacetSnapshotLibraries(t, pool)
	contentID := facetSnapshotSeedID(t, pool, tv)
	snapshots := NewFacetSnapshots(pool)
	snapshots.poll = 10 * time.Millisecond
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		snapshots.Run(ctx)
	}()
	defer func() {
		cancel()
		<-done
	}()
	sent := false
	deadline := time.Now().Add(30 * time.Second)
	for {
		var built, marked int
		if err := pool.QueryRow(t.Context(), `
			SELECT COUNT(*) FILTER (WHERE built_at IS NOT NULL), COUNT(*) FILTER (WHERE changed_at IS NOT NULL)
			FROM catalog_facet_snapshots WHERE media_folder_id = ANY($1)`, []int{movies, movies2, tv}).Scan(&built, &marked); err != nil {
			t.Fatal(err)
		}
		if built == 3 && !sent {
			sent = true
			for i := range 50 {
				go snapshots.LibraryChanged([]int{movies, movies2}[i%2])
				go snapshots.ItemChanged(contentID)
			}
		} else if sent && marked == 3 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("after 30 s: %d of 3 built, %d of 3 marked", built, marked)
		}
		time.Sleep(10 * time.Millisecond) //nolint:forbidigo // polls catalog_facet_snapshots, the observable build state
	}
}

// buildFacetSnapshots runs one build pass and fails the test if the pass
// itself fails.
func buildFacetSnapshots(t *testing.T, snapshots *FacetSnapshots) facetSnapshotPass {
	t.Helper()
	pass, err := snapshots.buildDue(t.Context())
	if err != nil {
		t.Fatalf("build pass: %v", err)
	}
	return pass
}

func containsAny(values, wanted []int) bool {
	return slices.ContainsFunc(values, func(v int) bool { return slices.Contains(wanted, v) })
}

// facetSnapshotChangedAt returns a library's pending change, nil when none.
func facetSnapshotChangedAt(t *testing.T, pool *pgxpool.Pool, libraryID int) *time.Time {
	t.Helper()
	var changedAt *time.Time
	if err := pool.QueryRow(t.Context(), `SELECT changed_at FROM catalog_facet_snapshots WHERE media_folder_id = $1`, libraryID).Scan(&changedAt); err != nil {
		t.Fatal(err)
	}
	return changedAt
}

// facetSnapshotSeedID returns the content ID of a title in libraryID.
func facetSnapshotSeedID(t *testing.T, pool *pgxpool.Pool, libraryID int) string {
	t.Helper()
	var contentID string
	if err := pool.QueryRow(t.Context(), `SELECT content_id FROM media_item_libraries WHERE media_folder_id = $1 ORDER BY content_id LIMIT 1`, libraryID).Scan(&contentID); err != nil {
		t.Fatal(err)
	}
	return contentID
}

// seedFacetSnapshotLibraries seeds two movie libraries and a TV library whose
// titles and files exercise every facet, and returns their IDs.
func seedFacetSnapshotLibraries(t *testing.T, pool *pgxpool.Pool) (movies, movies2, tv int) {
	t.Helper()
	ctx := t.Context()
	p := fmt.Sprintf("facetsnap-%d", time.Now().UnixNano())
	exec := func(sql string, args ...any) { t.Helper(); batchEquivExec(t, pool, sql, args...) }

	for _, row := range []struct {
		kind, name string
		id         *int
	}{{"movies", p + "-movies", &movies}, {"movies", p + "-movies2", &movies2}, {"series", p + "-tv", &tv}} {
		if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ($1, $2, true) RETURNING id`, row.kind, row.name).Scan(row.id); err != nil {
			t.Fatal(err)
		}
	}
	folders := []int{movies, movies2, tv}
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = pool.Exec(ctx, `DELETE FROM media_files WHERE content_id LIKE $1`, p+"-%")
		_, _ = pool.Exec(ctx, `DELETE FROM media_items WHERE content_id LIKE $1`, p+"-%")
		_, _ = pool.Exec(ctx, `DELETE FROM media_folders WHERE id = ANY($1)`, folders)
	})

	id := func(name string) string { return p + "-" + name }
	// Movies holds 1,100 studios of its own and Movies 2 another 600, mixed
	// case and punctuation so that byte order and the database's collation
	// disagree; a padded and a blank studio test trimming.
	var studiosA, studiosB []string
	for i := range 1100 {
		studiosA = append(studiosA, fmt.Sprintf("%s Studio-%04d", []string{"a", "B", "c"}[i%3], i))
	}
	for i := range 600 {
		studiosB = append(studiosB, fmt.Sprintf("%s Studio %04d", []string{"A", "b", "C"}[i%3], i))
	}
	studiosA = append(studiosA, "  Padded Studio ", " ")
	exec(`INSERT INTO media_items (content_id, type, title, year, genres, studios, countries, original_language, content_rating) VALUES
		($1, 'movie', 'One', 1999, '{" Drama ",Crime}', $5, '{US," "}', ' en ', 'R'),
		($2, 'movie', 'Two', 2005, '{Comedy}', '{Zeta,Alpha}', '{FR}', 'fr', ''),
		($3, 'movie', 'Three', 0, '{}', $6, '{}', '', 'PG-13'),
		($4, 'series', 'Show', 2010, '{Drama,"Sci-Fi"}', '{}', '{GB}', 'en', 'TV-MA')`,
		id("m1"), id("m2"), id("m3"), id("s1"), studiosA, studiosB)
	exec(`UPDATE media_items SET networks = '{HBO," BBC "}' WHERE content_id = $1`, id("s1"))
	// An item in no library adds nothing.
	exec(`INSERT INTO media_items (content_id, type, title, year, genres, studios) VALUES ($1, 'movie', 'Orphan', 1970, '{Orphaned}', '{Orphan Studio}')`, id("orphan"))
	exec(`INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES
		($1, $5), ($2, $5), ($2, $6), ($3, $6), ($4, $7)`, id("m1"), id("m2"), id("m3"), id("s1"), movies, movies2, tv)

	file := func(contentID string, folder int, name, resolution, audio, subtitles, external string, missing bool) {
		t.Helper()
		var missingSince *time.Time
		if missing {
			now := time.Now()
			missingSince = &now
		}
		exec(`INSERT INTO media_files (content_id, media_folder_id, file_path, resolution, audio_tracks, subtitle_tracks, external_subtitles, missing_since)
			VALUES ($1, $2, $3, NULLIF($4, '<null>'), $5::jsonb, $6::jsonb, NULLIF($7, 'null')::jsonb, $8)`,
			contentID, folder, "/"+p+"/"+name, resolution, audio, subtitles, external, missingSince)
	}
	tracks := func(languages ...string) string {
		var parts []string
		for _, language := range languages {
			parts = append(parts, fmt.Sprintf(`{"language":%q}`, language))
		}
		return "[" + strings.Join(parts, ",") + "]"
	}
	file(id("m1"), movies, "m1-1080.mkv", "1080p", tracks("eng", "fre"), tracks("spa"), tracks("GER"), false)
	// Stored in Movies 2: a viewer without access to it cannot play it.
	file(id("m1"), movies2, "m1-2160.mkv", "2160p", tracks("jpn"), tracks("zh-Hant"), `[]`, false)
	file(id("m1"), movies, "m1-missing.mkv", "720p", tracks("kor"), tracks("kor"), tracks("kor"), true)
	file(id("m2"), movies2, "m2-720.mkv", " 720p ", tracks("ita"), `[]`, tracks("pt-BR", ""), false)
	file(id("m3"), movies2, "m3-4k.mkv", "4K", tracks("deu"), tracks("eng"), `null`, false)
	file(id("m3"), movies2, "m3-blank.mkv", " ", `[]`, `[]`, `[]`, false)
	file(id("s1"), tv, "s1-480.mkv", "480p", tracks("eng"), tracks("eng", "fre"), `[]`, false)
	file(id("s1"), tv, "s1-sd.mkv", "SD", tracks("hin"), `[]`, tracks("ara"), false)
	file(id("s1"), tv, "s1-none.mkv", "<null>", tracks("tha"), `[]`, `[]`, false)
	// A file without tracks still has a resolution.
	file(id("s1"), tv, "s1-bare.mkv", "1080i", `[]`, `[]`, `[]`, false)
	file(id("orphan"), movies, "orphan.mkv", "4320p", tracks("swe"), tracks("swe"), `[]`, false)

	return movies, movies2, tv
}

// compareFacetSnapshotWithLive fails the test where a snapshot list for
// filters differs from the live one or is not served, and reports whether the
// live studio list reached the cap.
func compareFacetSnapshotWithLive(t *testing.T, pool *pgxpool.Pool, snapshots *FacetSnapshots, filters BrowseFilters) (cappedStudios bool) {
	t.Helper()
	ctx := t.Context()
	live := NewBrowseRepository(pool)
	name := fmt.Sprintf("library %d, libraries %v, type %q, file access %v %q",
		filters.LibraryID, filters.LibraryIDs, filters.Type, filters.ScopeFacetFilesToAccess, filters.MaxPlaybackQuality)
	columns := map[string]func(context.Context, BrowseFilters) ([]string, error){
		columnGenres:           live.ListGenres,
		columnStudios:          live.ListStudios,
		columnNetworks:         live.ListNetworks,
		columnCountries:        live.ListCountries,
		columnOriginalLanguage: live.ListOriginalLanguages,
		columnContentRating:    live.ListContentRatings,
	}
	for column, list := range columns {
		want, err := list(ctx, filters)
		if err != nil {
			t.Fatalf("%s: live %s: %v", name, column, err)
		}
		got, served, err := snapshots.columnValues(ctx, column, filters, mediaItemsBaseRelation, "")
		if err != nil || !served {
			t.Fatalf("%s: snapshot did not serve %s: %v", name, column, err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %s\nsnapshot %q\nlive     %q", name, column, got, want)
		}
		if column == columnStudios && len(want) == catalogFacetMaxValues {
			cappedStudios = true
		}
	}
	files := map[string]func(context.Context, BrowseFilters) ([]string, error){
		facetSnapshotResolution: live.ListResolutions,
		facetSnapshotAudio:      live.ListAudioLanguages,
		facetSnapshotSubtitle:   live.ListSubtitleLanguages,
	}
	for facet, list := range files {
		want, err := list(ctx, filters)
		if err != nil {
			t.Fatalf("%s: live %s: %v", name, facet, err)
		}
		got, served, err := snapshots.fileValues(ctx, facet, filters, mediaItemsBaseRelation, "")
		if err != nil || !served {
			t.Fatalf("%s: snapshot did not serve %s: %v", name, facet, err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %s\nsnapshot %q\nlive     %q", name, facet, got, want)
		}
	}
	want, err := live.ListYears(ctx, filters)
	if err != nil {
		t.Fatalf("%s: live years: %v", name, err)
	}
	got, served, err := snapshots.years(ctx, filters)
	if err != nil || !served {
		t.Fatalf("%s: snapshot did not serve years: %v", name, err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%s: years\nsnapshot %v\nlive     %v", name, got, want)
	}
	return cappedStudios
}
