package scanner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/models"
)

// podcastSubtreeFixture is a podcast library on disk and in the database,
// scanned with a fake ffprobe that prints each episode file's content: every
// episode file holds the ffprobe JSON for its own tags.
type podcastSubtreeFixture struct {
	pool        *pgxpool.Pool
	scanner     *Scanner
	folder      *models.MediaFolder
	root        string
	ffprobePath string
}

func newPodcastSubtreeFixture(t *testing.T) *podcastSubtreeFixture {
	t.Helper()
	pool := newScannerTestPool(t)
	ctx := context.Background()

	base := t.TempDir()
	root := filepath.Join(base, "podcasts")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatalf("mkdir library root: %v", err)
	}
	ffprobePath := filepath.Join(base, "ffprobe")
	writeFakeTool(t, ffprobePath, "#!/bin/sh\nfor last; do :; done\ncat \"$last\"\n")

	folder := &models.MediaFolder{Type: "podcasts", Name: "Podcast subtree test", Enabled: true, Paths: []string{root}}
	if err := pool.QueryRow(ctx,
		`INSERT INTO media_folders (type, name, enabled) VALUES ($1, $2, true) RETURNING id`,
		folder.Type, folder.Name,
	).Scan(&folder.ID); err != nil {
		t.Fatalf("seed folder: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO media_folder_paths (media_folder_id, path) VALUES ($1, $2)`, folder.ID, root,
	); err != nil {
		t.Fatalf("seed folder path: %v", err)
	}
	t.Cleanup(func() {
		// Items are found through both files and memberships, so an item a
		// broken scan left behind is removed too. Episodes cascade with them.
		_, _ = pool.Exec(ctx, `
			DELETE FROM media_items WHERE content_id IN (
				SELECT content_id FROM media_files WHERE media_folder_id = $1 AND content_id IS NOT NULL
				UNION
				SELECT content_id FROM media_item_libraries WHERE media_folder_id = $1
			)`, folder.ID)
		_, _ = pool.Exec(ctx, `DELETE FROM media_files WHERE media_folder_id = $1`, folder.ID)
		_, _ = pool.Exec(ctx, `DELETE FROM media_folder_paths WHERE media_folder_id = $1`, folder.ID)
		_, _ = pool.Exec(ctx, `DELETE FROM media_folders WHERE id = $1`, folder.ID)
	})

	return &podcastSubtreeFixture{
		pool:        pool,
		scanner:     NewScanner(NewFileRepository(pool), ffprobePath, nil, 2, false, 0),
		folder:      folder,
		root:        root,
		ffprobePath: ffprobePath,
	}
}

// addEpisode writes an episode file whose content is the ffprobe output for
// its album, title and track tags, and returns its path.
func (f *podcastSubtreeFixture) addEpisode(t *testing.T, show, file, album, title, track string) string {
	t.Helper()
	probe, err := json.Marshal(map[string]any{
		"format": map[string]any{
			"format_name": "mp3",
			"duration":    "61",
			"bit_rate":    "128000",
			"tags":        map[string]string{"album": album, "title": title, "track": track},
		},
		"streams": []map[string]any{{"index": 0, "codec_type": "audio", "codec_name": "mp3", "channels": 2}},
	})
	if err != nil {
		t.Fatalf("marshal probe output: %v", err)
	}
	path := filepath.Join(f.root, show, file)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir show: %v", err)
	}
	if err := os.WriteFile(path, probe, 0o644); err != nil {
		t.Fatalf("write episode: %v", err)
	}
	return path
}

func (f *podcastSubtreeFixture) scanFolder(t *testing.T) *ScanResult {
	t.Helper()
	result, err := f.scanner.ScanFolder(context.Background(), f.folder)
	if err != nil {
		t.Fatalf("ScanFolder: %v", err)
	}
	if result == nil {
		t.Fatal("ScanFolder returned no result")
	}
	return result
}

func (f *podcastSubtreeFixture) scanSubtree(t *testing.T, path string) *ScanResult {
	t.Helper()
	result, err := f.scanner.ScanSubtree(context.Background(), f.folder, path)
	if err != nil {
		t.Fatalf("ScanSubtree(%s): %v", path, err)
	}
	if result == nil {
		t.Fatalf("ScanSubtree(%s) returned no result", path)
	}
	return result
}

// requireCounts fails unless the scan reported exactly these changes; the
// ingest publishes its catalog event only for a scan that reports one.
func requireCounts(t *testing.T, scope string, got *ScanResult, newFiles, updated, unchanged, missing int) {
	t.Helper()
	if got.New != newFiles || got.Updated != updated || got.Unchanged != unchanged || got.Missing != missing {
		t.Fatalf("scan of %s: new=%d updated=%d unchanged=%d missing=%d, want new=%d updated=%d unchanged=%d missing=%d",
			scope, got.New, got.Updated, got.Unchanged, got.Missing, newFiles, updated, unchanged, missing)
	}
}

// podcastFileRow is a media_files row with the item it links to.
type podcastFileRow struct {
	contentID         string
	episodeID         string
	baseType          string
	canonicalRootPath string
	itemType          string
	itemTitle         string
	missing           bool
	duration          float64
	codecAudio        string
	fileSize          int64
	hasModifiedAt     bool
}

func (f *podcastSubtreeFixture) fileRow(t *testing.T, path string) podcastFileRow {
	t.Helper()
	var row podcastFileRow
	if err := f.pool.QueryRow(context.Background(), `
		SELECT COALESCE(mf.content_id, ''), COALESCE(mf.episode_id, ''), COALESCE(mf.base_type, ''),
		       COALESCE(mf.canonical_root_path, ''), COALESCE(mi.type, ''), COALESCE(mi.title, ''),
		       mf.missing_since IS NOT NULL, COALESCE(mf.duration, 0)::float8, COALESCE(mf.codec_audio, ''),
		       COALESCE(mf.file_size, 0)::bigint, mf.file_modified_at IS NOT NULL
		FROM media_files mf
		LEFT JOIN media_items mi ON mi.content_id = mf.content_id
		WHERE mf.media_folder_id = $1 AND mf.file_path = $2
	`, f.folder.ID, path).Scan(
		&row.contentID, &row.episodeID, &row.baseType,
		&row.canonicalRootPath, &row.itemType, &row.itemTitle,
		&row.missing, &row.duration, &row.codecAudio,
		&row.fileSize, &row.hasModifiedAt,
	); err != nil {
		t.Fatalf("load media file %s: %v", path, err)
	}
	return row
}

// requireEpisodeOf fails unless the file is a present episode of a podcast
// show item rooted at showDir.
func (f *podcastSubtreeFixture) requireEpisodeOf(t *testing.T, path, showDir, showTitle string) podcastFileRow {
	t.Helper()
	row := f.fileRow(t, path)
	if row.contentID == "" || row.episodeID == "" {
		t.Fatalf("%s: content_id=%q episode_id=%q, want both set", path, row.contentID, row.episodeID)
	}
	if row.itemType != "podcast" || row.itemTitle != showTitle {
		t.Fatalf("%s: item type=%q title=%q, want podcast %q", path, row.itemType, row.itemTitle, showTitle)
	}
	if row.baseType != "podcast" || row.canonicalRootPath != showDir {
		t.Fatalf("%s: base_type=%q canonical_root_path=%q, want podcast %q", path, row.baseType, row.canonicalRootPath, showDir)
	}
	if row.missing {
		t.Fatalf("%s: marked missing, want present", path)
	}
	// The scanner records what it probed instead of clearing it.
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	if row.duration != 61 || row.codecAudio != "mp3" || row.fileSize != info.Size() || !row.hasModifiedAt {
		t.Fatalf("%s: duration=%v codec_audio=%q file_size=%d has_modified_at=%v, want 61 mp3 %d true",
			path, row.duration, row.codecAudio, row.fileSize, row.hasModifiedAt, info.Size())
	}
	return row
}

// requireListed fails unless the item exists and belongs to the library.
func (f *podcastSubtreeFixture) requireListed(t *testing.T, contentID string) {
	t.Helper()
	var listed bool
	if err := f.pool.QueryRow(context.Background(), `
		SELECT EXISTS (
			SELECT 1 FROM media_items mi
			JOIN media_item_libraries mil ON mil.content_id = mi.content_id
			WHERE mi.content_id = $1 AND mil.media_folder_id = $2
		)`, contentID, f.folder.ID).Scan(&listed); err != nil {
		t.Fatalf("check library membership of %s: %v", contentID, err)
	}
	if !listed {
		t.Fatalf("item %s is gone or no longer in the library", contentID)
	}
}

func (f *podcastSubtreeFixture) requireOnlyPodcastItems(t *testing.T) {
	t.Helper()
	var others int
	if err := f.pool.QueryRow(context.Background(), `
		SELECT count(*) FROM media_items
		WHERE type <> 'podcast' AND content_id IN (
			SELECT content_id FROM media_files WHERE media_folder_id = $1
			UNION
			SELECT content_id FROM media_item_libraries WHERE media_folder_id = $1
		)`, f.folder.ID).Scan(&others); err != nil {
		t.Fatalf("count non-podcast items: %v", err)
	}
	if others != 0 {
		t.Fatalf("library holds %d non-podcast items, want 0", others)
	}
}

// TestScanSubtreeIndexesPodcastShowFolders follows the reproduction in
// issue #2222: subtree scans of show folders must index new episodes and new
// shows with the podcast scanner, and must keep the show's identity so a later
// full scan finds the same items.
func TestScanSubtreeIndexesPodcastShowFolders(t *testing.T) {
	f := newPodcastSubtreeFixture(t)
	showA := filepath.Join(f.root, "Show A")
	showB := filepath.Join(f.root, "Show B")

	episodeOne := f.addEpisode(t, "Show A", "Episode 1.mp3", "Show A", "Episode One", "1")
	f.scanFolder(t)
	before := f.requireEpisodeOf(t, episodeOne, showA, "Show A")

	episodeTwo := f.addEpisode(t, "Show A", "Episode 2.mp3", "Show A", "Episode Two", "2")
	pilot := f.addEpisode(t, "Show B", "Episode 1.mp3", "Show B", "Pilot", "1")
	requireCounts(t, "Show A", f.scanSubtree(t, showA), 1, 0, 1, 0)
	requireCounts(t, "Show B", f.scanSubtree(t, showB), 1, 0, 0, 0)

	afterOne := f.requireEpisodeOf(t, episodeOne, showA, "Show A")
	if afterOne.contentID != before.contentID || afterOne.episodeID != before.episodeID {
		t.Fatalf("Episode 1 moved from show %s episode %s to show %s episode %s",
			before.contentID, before.episodeID, afterOne.contentID, afterOne.episodeID)
	}
	afterTwo := f.requireEpisodeOf(t, episodeTwo, showA, "Show A")
	if afterTwo.contentID != before.contentID {
		t.Fatalf("Episode 2 content_id = %s, want Show A %s", afterTwo.contentID, before.contentID)
	}
	if afterTwo.episodeID == afterOne.episodeID {
		t.Fatalf("Episode 2 shares episode_id %s with Episode 1", afterTwo.episodeID)
	}
	showBRow := f.requireEpisodeOf(t, pilot, showB, "Show B")
	if showBRow.contentID == before.contentID {
		t.Fatalf("Show B shares content_id %s with Show A", showBRow.contentID)
	}
	f.requireOnlyPodcastItems(t)
	// Nothing changed since, so a rescan reports nothing to publish.
	requireCounts(t, "Show A again", f.scanSubtree(t, showA), 0, 0, 2, 0)
	// A retagged episode keeps its path but is reported as updated.
	f.addEpisode(t, "Show A", "Episode 2.mp3", "Show A", "Episode Two, retagged", "2")
	requireCounts(t, "retagged Show A", f.scanSubtree(t, showA), 0, 1, 1, 0)

	// The full scan that rebuilt Show A under a new content ID in the issue
	// must now find both shows where the subtree scans left them.
	f.scanFolder(t)
	for _, check := range []struct {
		path, showDir, title string
		want                 podcastFileRow
	}{
		{episodeOne, showA, "Show A", afterOne},
		{episodeTwo, showA, "Show A", afterTwo},
		{pilot, showB, "Show B", showBRow},
	} {
		got := f.requireEpisodeOf(t, check.path, check.showDir, check.title)
		if got.contentID != check.want.contentID || got.episodeID != check.want.episodeID {
			t.Fatalf("full scan moved %s from show %s episode %s to show %s episode %s",
				check.path, check.want.contentID, check.want.episodeID, got.contentID, got.episodeID)
		}
	}
	f.requireOnlyPodcastItems(t)
}

// TestScanSubtreeReconcilesOnlyTheScannedPodcastShow checks that a show-folder
// scan marks missing only the files of that show and leaves the other shows in
// the library, and that it leaves a show folder alone when it cannot verify
// it: emptied shows wait for a full scan even when the empty-cleanup
// confirmation is granted, and vanished shows wait for a full scan.
func TestScanSubtreeReconcilesOnlyTheScannedPodcastShow(t *testing.T) {
	f := newPodcastSubtreeFixture(t)
	showA := filepath.Join(f.root, "Show A")
	showB := filepath.Join(f.root, "Show B")
	showC := filepath.Join(f.root, "Show C")

	keptA := f.addEpisode(t, "Show A", "Episode 1.mp3", "Show A", "Kept", "1")
	removedA := f.addEpisode(t, "Show A", "Episode 2.mp3", "Show A", "Removed", "2")
	removedB := f.addEpisode(t, "Show B", "Episode 1.mp3", "Show B", "Removed", "1")
	removedC := f.addEpisode(t, "Show C", "Episode 1.mp3", "Show C", "Removed", "1")
	notes := filepath.Join(showA, "notes")
	if err := os.Mkdir(notes, 0o755); err != nil {
		t.Fatalf("mkdir notes: %v", err)
	}
	f.scanFolder(t)
	showBID := f.fileRow(t, removedB).contentID
	showCID := f.fileRow(t, removedC).contentID

	for _, path := range []string{removedA, removedB} {
		if err := os.Remove(path); err != nil {
			t.Fatalf("remove %s: %v", path, err)
		}
	}
	if err := os.RemoveAll(showC); err != nil {
		t.Fatalf("remove Show C: %v", err)
	}

	// A folder inside the show stands for the whole show folder.
	requireCounts(t, "Show A/notes", f.scanSubtree(t, notes), 0, 0, 1, 1)
	f.requireEpisodeOf(t, keptA, showA, "Show A")
	if !f.fileRow(t, removedA).missing {
		t.Fatal("deleted Show A episode is still present after scanning Show A")
	}
	if f.fileRow(t, removedB).missing {
		t.Fatal("scanning Show A marked a Show B episode missing")
	}
	if f.fileRow(t, removedC).missing {
		t.Fatal("scanning Show A marked a Show C episode missing")
	}
	f.requireListed(t, showBID)
	f.requireListed(t, showCID)

	// Show B's folder is now empty, which is also what a lost mount looks
	// like. Even with the operator's empty-cleanup confirmation granted, a
	// subtree scan leaves the rows and the confirmation for a full scan.
	if _, err := f.pool.Exec(context.Background(),
		`UPDATE media_folders SET allow_empty_cleanup_once = true WHERE id = $1`, f.folder.ID,
	); err != nil {
		t.Fatalf("grant empty cleanup: %v", err)
	}
	requireCounts(t, "emptied Show B", f.scanSubtree(t, showB), 0, 0, 0, 0)
	if f.fileRow(t, removedB).missing {
		t.Fatal("subtree scan of an emptied show folder marked its episode missing")
	}
	f.requireListed(t, showBID)
	var allowed bool
	if err := f.pool.QueryRow(context.Background(),
		`SELECT allow_empty_cleanup_once FROM media_folders WHERE id = $1`, f.folder.ID,
	).Scan(&allowed); err != nil {
		t.Fatalf("read empty cleanup confirmation: %v", err)
	}
	if !allowed {
		t.Fatal("subtree scan consumed the empty-cleanup confirmation")
	}

	// Show C's folder is gone. Only a full scan retires it, and a scan that
	// indexes nothing leaves the folder's catalog state alone: it does not
	// even run the membership repair, so a membership removed by hand stays
	// removed until a scan that indexes runs.
	showAID := f.fileRow(t, keptA).contentID
	if _, err := f.pool.Exec(context.Background(),
		`DELETE FROM media_item_libraries WHERE content_id = $1 AND media_folder_id = $2`, showAID, f.folder.ID,
	); err != nil {
		t.Fatalf("remove Show A membership: %v", err)
	}
	requireCounts(t, "vanished Show C", f.scanSubtree(t, showC), 0, 0, 0, 0)
	if f.fileRow(t, removedC).missing {
		t.Fatal("subtree scan of a vanished show folder marked its episode missing")
	}
	f.requireListed(t, showCID)
	var repaired bool
	if err := f.pool.QueryRow(context.Background(),
		`SELECT EXISTS (SELECT 1 FROM media_item_libraries WHERE content_id = $1 AND media_folder_id = $2)`, showAID, f.folder.ID,
	).Scan(&repaired); err != nil {
		t.Fatalf("check Show A membership: %v", err)
	}
	if repaired {
		t.Fatal("subtree scan of a vanished show folder ran the folder-wide membership repair")
	}

	f.scanFolder(t)
	for _, path := range []string{removedB, removedC} {
		if !f.fileRow(t, path).missing {
			t.Fatalf("%s is still present after a full scan", path)
		}
	}
	f.requireOnlyPodcastItems(t)

	// A file that comes back is reported as a change too.
	f.addEpisode(t, "Show B", "Episode 1.mp3", "Show B", "Removed", "1")
	requireCounts(t, "restored Show B", f.scanSubtree(t, showB), 0, 1, 0, 0)
	f.requireEpisodeOf(t, removedB, showB, "Show B")
	f.requireOnlyPodcastItems(t)
}

// membershipInsertHook runs a callback once, right before the first query that
// inserts a podcast show's library membership, with that query's arguments.
type membershipInsertHook struct {
	once sync.Once
	run  func(args []any)
}

func (h *membershipInsertHook) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if strings.Contains(data.SQL, "INSERT INTO media_item_libraries") && strings.Contains(data.SQL, "VALUES ($1, $2, NOW())") {
		h.once.Do(func() { h.run(data.Args) })
	}
	return ctx
}

func (*membershipInsertHook) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// scannerOnOwnPool returns a scanner on its own connection pool, named so the
// test can find its sessions, with an optional query tracer and pool size (0
// keeps pgxpool's default). It stands in for another scan of the same library,
// on this node or another.
func (f *podcastSubtreeFixture) scannerOnOwnPool(t *testing.T, name string, tracer pgx.QueryTracer, maxConns int32) *Scanner {
	t.Helper()
	cfg, err := pgxpool.ParseConfig(os.Getenv("SILO_TEST_DATABASE_URL"))
	if err != nil {
		t.Fatalf("parse database URL: %v", err)
	}
	cfg.ConnConfig.RuntimeParams["application_name"] = name
	cfg.ConnConfig.Tracer = tracer
	if maxConns > 0 {
		cfg.MaxConns = maxConns
	}
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatalf("connect %s pool: %v", name, err)
	}
	t.Cleanup(pool.Close)
	return NewScanner(NewFileRepository(pool), f.ffprobePath, nil, 2, false, 0)
}

// A library root nested inside a show folder holds shows of its own. A scan of
// the enclosing show lists only that show's episodes, so it must not mark the
// nested root's episodes missing.
func TestPodcastShowScanLeavesANestedLibraryRootAlone(t *testing.T) {
	f := newPodcastSubtreeFixture(t)
	showA := filepath.Join(f.root, "Show A")
	nestedRoot := filepath.Join(showA, "extra")
	if _, err := f.pool.Exec(context.Background(),
		`INSERT INTO media_folder_paths (media_folder_id, path) VALUES ($1, $2)`, f.folder.ID, nestedRoot,
	); err != nil {
		t.Fatalf("seed nested folder path: %v", err)
	}
	f.folder.Paths = append(f.folder.Paths, nestedRoot)

	f.addEpisode(t, "Show A", "Episode 1.mp3", "Show A", "One", "1")
	nestedEpisode := f.addEpisode(t, filepath.Join("Show A", "extra", "Show B"), "Episode 1.mp3", "Show B", "One", "1")
	showB := filepath.Join(nestedRoot, "Show B")
	f.scanFolder(t)
	f.requireEpisodeOf(t, nestedEpisode, showB, "Show B")

	requireCounts(t, "Show A", f.scanSubtree(t, showA), 0, 0, 1, 0)
	f.requireEpisodeOf(t, nestedEpisode, showB, "Show B")
}

// The outer library root's ignore files apply below a library root nested in
// it, in the full scan and in a show scan alike. When only one of them honored
// the outer rules, each scan undid the other's work on an excluded show.
func TestOuterRootIgnoreFileExcludesAShowInANestedLibraryRoot(t *testing.T) {
	f := newPodcastSubtreeFixture(t)
	nestedRoot := filepath.Join(f.root, "Show A", "extra")
	if _, err := f.pool.Exec(context.Background(),
		`INSERT INTO media_folder_paths (media_folder_id, path) VALUES ($1, $2)`, f.folder.ID, nestedRoot,
	); err != nil {
		t.Fatalf("seed nested folder path: %v", err)
	}
	f.folder.Paths = append([]string{nestedRoot}, f.folder.Paths...)
	if err := os.WriteFile(filepath.Join(f.root, ".siloignore"), []byte("Show A/extra/Excluded*\n"), 0o644); err != nil {
		t.Fatalf("write .siloignore: %v", err)
	}
	kept := f.addEpisode(t, filepath.Join("Show A", "extra", "Show B"), "Episode 1.mp3", "Show B", "One", "1")
	excluded := f.addEpisode(t, filepath.Join("Show A", "extra", "Excluded Show"), "Episode 1.mp3", "Excluded Show", "One", "1")
	requireNotCataloged := func(scan string) {
		t.Helper()
		var present int
		if err := f.pool.QueryRow(context.Background(),
			`SELECT count(*) FROM media_files WHERE media_folder_id = $1 AND file_path = $2 AND missing_since IS NULL`,
			f.folder.ID, excluded,
		).Scan(&present); err != nil {
			t.Fatalf("count excluded episode: %v", err)
		}
		if present != 0 {
			t.Fatalf("%s cataloged %s, which the outer root's .siloignore excludes", scan, excluded)
		}
	}

	f.scanFolder(t)
	requireNotCataloged("full scan")
	f.requireEpisodeOf(t, kept, filepath.Dir(kept), "Show B")
	f.scanSubtree(t, filepath.Dir(excluded))
	requireNotCataloged("show scan")
}

// TestPodcastShowSurvivesConcurrentMembershipSweep covers two scans of one
// podcast library running side by side, as subtree scans of different shows
// do. While one scan writes a new show, the other's folder-wide membership
// sweep runs. The sweep must not find the new show's files without their
// membership and delete the show.
func TestPodcastShowSurvivesConcurrentMembershipSweep(t *testing.T) {
	f := newPodcastSubtreeFixture(t)
	ctx := context.Background()
	f.addEpisode(t, "Show A", "Episode 1.mp3", "Show A", "Episode One", "1")
	f.scanFolder(t)
	pilot := f.addEpisode(t, "Show B", "Episode 1.mp3", "Show B", "Pilot", "1")

	var sweepRan bool
	var sweepErr error
	scanning := f.scannerOnOwnPool(t, "podcast-sweep-race", &membershipInsertHook{run: func([]any) {
		sweepRan = true
		_, _, _, sweepErr = f.scanner.sweepMissingAndReconcile(ctx, f.folder, false)
	}}, 0)
	if _, err := scanning.ScanSubtree(ctx, f.folder, filepath.Join(f.root, "Show B")); err != nil {
		t.Fatalf("ScanSubtree(Show B) with a concurrent sweep: %v", err)
	}
	if !sweepRan {
		t.Fatal("the concurrent sweep never ran; the membership insert was not traced")
	}
	if sweepErr != nil {
		t.Fatalf("concurrent sweep: %v", sweepErr)
	}
	row := f.requireEpisodeOf(t, pilot, filepath.Join(f.root, "Show B"), "Show B")
	f.requireListed(t, row.contentID)
	f.requireOnlyPodcastItems(t)
}

// TestConcurrentScansOfANewPodcastShowCreateOneShow covers two scans indexing
// the same new show at once, such as a show folder scan next to a full scan,
// on one node or two. The second scan must wait for the first and reuse the
// show it created, not create a show of its own and take the files over.
func TestConcurrentScansOfANewPodcastShowCreateOneShow(t *testing.T) {
	f := newPodcastSubtreeFixture(t)
	ctx := context.Background()
	f.addEpisode(t, "Show A", "Episode 1.mp3", "Show A", "Episode One", "1")
	f.scanFolder(t)
	pilot := f.addEpisode(t, "Show B", "Episode 1.mp3", "Show B", "Pilot", "1")
	showB := filepath.Join(f.root, "Show B")

	second := f.scannerOnOwnPool(t, "podcast-second-scan", nil, 0)
	secondFinished := make(chan struct{})
	var secondErr error
	var firstShowID string
	first := f.scannerOnOwnPool(t, "podcast-first-scan", &membershipInsertHook{run: func(args []any) {
		firstShowID = fmt.Sprint(args[0])
		go func() {
			defer close(secondFinished)
			_, secondErr = second.ScanSubtree(ctx, f.folder, showB)
		}()
		// Hold the first scan inside its write until the second scan is
		// blocked behind it, or has finished without waiting.
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			var blocked bool
			if err := f.pool.QueryRow(ctx, `
				SELECT EXISTS (
					SELECT 1 FROM pg_stat_activity
					WHERE application_name = 'podcast-second-scan' AND wait_event_type = 'Lock'
				)`).Scan(&blocked); err != nil {
				t.Errorf("read the second scan's state: %v", err)
				return
			}
			if blocked {
				return
			}
			select {
			case <-secondFinished:
				return
			case <-time.After(10 * time.Millisecond):
			}
		}
		t.Error("the second scan neither blocked nor finished")
	}}, 0)
	if _, err := first.ScanSubtree(ctx, f.folder, showB); err != nil {
		t.Fatalf("first ScanSubtree(Show B): %v", err)
	}
	select {
	case <-secondFinished:
	case <-time.After(10 * time.Second):
		t.Fatal("the second scan did not finish")
	}
	if secondErr != nil {
		t.Fatalf("second ScanSubtree(Show B): %v", secondErr)
	}
	if firstShowID == "" {
		t.Fatal("the first scan's membership insert was not traced")
	}

	row := f.requireEpisodeOf(t, pilot, showB, "Show B")
	if row.contentID != firstShowID {
		t.Fatalf("Show B ended up as %s, want the show the first scan created, %s", row.contentID, firstShowID)
	}
	var shows int
	if err := f.pool.QueryRow(ctx, `
		SELECT count(*) FROM media_items
		WHERE type = 'podcast' AND title = 'Show B' AND content_id IN (
			SELECT content_id FROM media_item_libraries WHERE media_folder_id = $1
		)`, f.folder.ID).Scan(&shows); err != nil {
		t.Fatalf("count Show B items: %v", err)
	}
	if shows != 1 {
		t.Fatalf("library holds %d Show B items, want 1", shows)
	}
	f.requireOnlyPodcastItems(t)
}

// TestPodcastShowScanWritesTheShowInItsTransaction: a show scan finds or
// creates the show and writes its episodes, files and membership in the show's
// transaction. A scan that stops before the commit, such as a canceled scan
// or a stopping node, leaves nothing behind, so the next scan creates the
// show once. The scan needs no connection besides the transaction's, so a
// one-connection pool is enough.
func TestPodcastShowScanWritesTheShowInItsTransaction(t *testing.T) {
	cases := []struct {
		name               string
		show               string
		maxConns           int32
		cancelBeforeCommit bool
	}{
		{name: "a scan canceled before the commit", show: "Interrupted Show", maxConns: 20, cancelBeforeCommit: true},
		{name: "a one-connection pool", show: "Single Connection Show", maxConns: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newPodcastSubtreeFixture(t)
			pilot := f.addEpisode(t, tc.show, "Episode 1.mp3", tc.show, "Pilot", "1")
			showDir := filepath.Join(f.root, tc.show)
			t.Cleanup(func() {
				_, _ = f.pool.Exec(context.Background(),
					`DELETE FROM media_items WHERE type = 'podcast' AND title = $1`, tc.show)
			})

			// A scan waiting on a second connection fails at this deadline.
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			var tracer pgx.QueryTracer
			if tc.cancelBeforeCommit {
				tracer = &membershipInsertHook{run: func([]any) { cancel() }}
			}
			scanning := f.scannerOnOwnPool(t, "podcast-show-transaction", tracer, tc.maxConns)
			_, err := scanning.ScanSubtree(ctx, f.folder, showDir)
			if tc.cancelBeforeCommit {
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("ScanSubtree(%s) canceled in its transaction: err=%v, want context.Canceled", tc.show, err)
				}
				f.scanSubtree(t, showDir)
			} else if err != nil {
				t.Fatalf("ScanSubtree(%s): %v", tc.show, err)
			}

			row := f.requireEpisodeOf(t, pilot, showDir, tc.show)
			f.requireListed(t, row.contentID)
			var shows, episodes int
			if err := f.pool.QueryRow(context.Background(), `
				SELECT count(DISTINCT mi.content_id), count(e.content_id)
				FROM media_items mi
				LEFT JOIN episodes e ON e.series_id = mi.content_id
				WHERE mi.type = 'podcast' AND mi.title = $1`, tc.show).Scan(&shows, &episodes); err != nil {
				t.Fatalf("count %s items: %v", tc.show, err)
			}
			if shows != 1 || episodes != 1 {
				t.Fatalf("%s: %d show items with %d episodes, want 1 show with 1 episode", tc.show, shows, episodes)
			}
		})
	}
}

// TestScanSubtreeCountsOnlyTheEpisodesItIndexed: an episode still being
// written is skipped until a later scan, so the scan that skips it reports no
// change for it. A new one has no row yet, and one that comes back stays
// missing. Otherwise every scan during a download publishes a catalog event
// for a catalog that didn't change.
func TestScanSubtreeCountsOnlyTheEpisodesItIndexed(t *testing.T) {
	f := newPodcastSubtreeFixture(t)
	// Prints the probe stored in the file, then grows the file while a
	// ".growing" marker sits beside it, as a download still being written would.
	writeFakeTool(t, f.ffprobePath, "#!/bin/sh\nfor last; do :; done\ncat \"$last\"\n"+
		"if [ -e \"$last.growing\" ]; then printf ' ' >> \"$last\"; fi\n")
	show := filepath.Join(f.root, "Show A")
	f.addEpisode(t, "Show A", "01.mp3", "Show A", "One", "1")
	returning := f.addEpisode(t, "Show A", "02.mp3", "Show A", "Two", "2")
	requireCounts(t, show, f.scanSubtree(t, show), 2, 0, 0, 0)

	if err := os.Remove(returning); err != nil {
		t.Fatalf("remove episode: %v", err)
	}
	requireCounts(t, show, f.scanSubtree(t, show), 0, 0, 1, 1)

	f.addEpisode(t, "Show A", "02.mp3", "Show A", "Two", "2")
	downloading := f.addEpisode(t, "Show A", "03.mp3", "Show A", "Three", "3")
	for _, path := range []string{returning, downloading} {
		if err := os.WriteFile(path+".growing", nil, 0o644); err != nil {
			t.Fatalf("mark %s growing: %v", path, err)
		}
	}
	// The returning episode's row is unchanged: it is still missing.
	requireCounts(t, show, f.scanSubtree(t, show), 0, 0, 2, 0)
	if !f.fileRow(t, returning).missing {
		t.Fatalf("%s: present while it is still being written, want it still missing", returning)
	}
	var rows int
	if err := f.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM media_files WHERE media_folder_id = $1 AND file_path = $2`, f.folder.ID, downloading,
	).Scan(&rows); err != nil {
		t.Fatalf("count rows for %s: %v", downloading, err)
	}
	if rows != 0 {
		t.Fatalf("%s: %d rows while it is still being written, want none", downloading, rows)
	}

	// Once both have settled, the next scan indexes and counts them.
	for _, path := range []string{returning, downloading} {
		if err := os.Remove(path + ".growing"); err != nil {
			t.Fatalf("unmark %s: %v", path, err)
		}
	}
	requireCounts(t, show, f.scanSubtree(t, show), 1, 1, 1, 0)
	f.requireEpisodeOf(t, returning, show, "Show A")
	f.requireEpisodeOf(t, downloading, show, "Show A")
}

// TestScanFolderCountsPodcastEpisodes covers issue #5526: a podcast library
// scan returned an empty ScanResult, so library ingest never announced the
// change and Home rows kept the old shows until their cache expired. Like a
// show folder scan, a library scan counts new, retagged and newly missing
// episode files, and a scan that changes nothing reports no change.
func TestScanFolderCountsPodcastEpisodes(t *testing.T) {
	f := newPodcastSubtreeFixture(t)
	f.addEpisode(t, "Show A", "01.mp3", "Show A", "One", "1")
	removed := f.addEpisode(t, "Show A", "02.mp3", "Show A", "Two", "2")
	requireCounts(t, "library", f.scanFolder(t), 2, 0, 0, 0)
	requireCounts(t, "library", f.scanFolder(t), 0, 0, 2, 0)

	f.addEpisode(t, "Show A", "01.mp3", "Show A", "One, retagged", "1")
	requireCounts(t, "library", f.scanFolder(t), 0, 1, 1, 0)

	if err := os.Remove(removed); err != nil {
		t.Fatalf("remove episode: %v", err)
	}
	requireCounts(t, "library", f.scanFolder(t), 0, 0, 1, 1)
	requireCounts(t, "library", f.scanFolder(t), 0, 0, 1, 0)

	// A scan of the library root is a library scan.
	f.addEpisode(t, "Show B", "01.mp3", "Show B", "Pilot", "1")
	requireCounts(t, f.root, f.scanSubtree(t, f.root), 1, 0, 1, 0)
}

// probeGate holds one ffprobe run of the fixture's fake tool: the run for the
// armed file writes gate/entered and waits for a line on gate/release.
type probeGate string

func (f *podcastSubtreeFixture) gateProbe(t *testing.T) probeGate {
	t.Helper()
	gate := filepath.Join(t.TempDir(), "gate")
	g := probeGate(gate)
	if err := os.Mkdir(gate, 0o755); err != nil {
		t.Fatalf("mkdir gate: %v", err)
	}
	for _, fifo := range []string{"entered", "release"} {
		if err := syscall.Mkfifo(filepath.Join(gate, fifo), 0o600); err != nil {
			t.Fatalf("mkfifo %s: %v", fifo, err)
		}
	}
	// A test that fails while the probe is held still lets it finish.
	t.Cleanup(func() { _ = g.releaseIfHeld() })
	writeFakeTool(t, f.ffprobePath, fmt.Sprintf("#!/bin/sh\nfor last; do :; done\nG=%q\n", gate)+
		"if [ \"$last\" = \"$(cat \"$G/target\" 2>/dev/null)\" ] && mkdir \"$G/taken\" 2>/dev/null; then\n"+
		"  echo entered > \"$G/entered\"\n  cat \"$G/release\" > /dev/null\nfi\n"+
		"cat \"$last\"\n")
	return g
}

func (g probeGate) arm(t *testing.T, path string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(string(g), "target"), []byte(path), 0o600); err != nil {
		t.Fatalf("arm probe gate: %v", err)
	}
}

// waitHeld returns once the armed probe is held, and fails if the scan
// finishes first.
func (g probeGate) waitHeld(t *testing.T, scanDone <-chan error) {
	t.Helper()
	entered := make(chan error, 1)
	go func() {
		_, err := os.ReadFile(filepath.Join(string(g), "entered"))
		entered <- err
	}()
	select {
	case err := <-entered:
		if err != nil {
			t.Fatalf("wait for the held probe: %v", err)
		}
	case err := <-scanDone:
		t.Fatalf("the scan finished before its probe was held: %v", err)
	}
}

func (g probeGate) release(t *testing.T) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(string(g), "release"), []byte("go\n"), 0o600); err != nil {
		t.Fatalf("release the held probe: %v", err)
	}
}

// releaseIfHeld releases a probe that is waiting, and returns at once when
// none is.
func (g probeGate) releaseIfHeld() error {
	fifo, err := os.OpenFile(filepath.Join(string(g), "release"), os.O_WRONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	_, err = fifo.WriteString("go\n")
	return errors.Join(err, fifo.Close())
}

// TestStalePodcastScanLeavesNewerCatalogStateAlone covers a scan that listed a
// show and is still probing it while another scan of the show indexes a change
// on disk, as a show folder scan next to a full scan does. When the stale scan
// finishes, a new episode the other scan cataloged must stay present, and an
// episode the other scan found removed must stay missing.
func TestStalePodcastScanLeavesNewerCatalogStateAlone(t *testing.T) {
	cases := []struct {
		name      string
		staleFull bool // the stale scan is a full library scan, not a show scan
		// The show lies in a library root nested in another show, and the
		// nested root is listed first.
		nestedRoot bool
		removed    bool // the other scan finds an episode removed, not a new one
	}{
		{name: "stale full scan, new episode", staleFull: true},
		{name: "stale full scan, new episode under a nested root listed first", staleFull: true, nestedRoot: true},
		{name: "stale show scan, new episode"},
		{name: "stale show scan, removed episode", removed: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newPodcastSubtreeFixture(t)
			ctx := context.Background()
			gate := f.gateProbe(t)

			showRel := "Show A"
			if tc.nestedRoot {
				nested := filepath.Join(f.root, "Show A", "extra")
				if _, err := f.pool.Exec(ctx,
					`INSERT INTO media_folder_paths (media_folder_id, path) VALUES ($1, $2)`, f.folder.ID, nested,
				); err != nil {
					t.Fatalf("seed nested folder path: %v", err)
				}
				f.folder.Paths = []string{nested, f.root}
				showRel = filepath.Join("Show A", "extra", "Show B")
			}
			showDir := filepath.Join(f.root, showRel)
			e1 := f.addEpisode(t, showRel, "01.mp3", "Show", "One", "1")
			e2 := f.addEpisode(t, showRel, "02.mp3", "Show", "Two", "2")
			e3 := filepath.Join(showDir, "03.mp3")
			if tc.removed {
				f.addEpisode(t, showRel, "03.mp3", "Show", "Three", "3")
			}
			f.scanFolder(t)

			// The stale scan stops on the last episode it lists, after
			// probing the others.
			last := e2
			if tc.removed {
				last = e3
			}
			gate.arm(t, last)
			staleDone := make(chan error, 1)
			go func() {
				var err error
				if tc.staleFull {
					_, err = f.scanner.ScanFolder(ctx, f.folder)
				} else {
					_, err = f.scanner.ScanSubtree(ctx, f.folder, showDir)
				}
				staleDone <- err
			}()
			gate.waitHeld(t, staleDone)

			if tc.removed {
				if err := os.Remove(e2); err != nil {
					t.Fatalf("remove episode: %v", err)
				}
			} else {
				f.addEpisode(t, showRel, "03.mp3", "Show", "Three", "3")
			}
			f.scanSubtree(t, showDir)
			gate.release(t)
			if err := <-staleDone; err != nil {
				t.Fatalf("stale scan: %v", err)
			}

			f.requireEpisodeOf(t, e1, showDir, "Show")
			if tc.removed {
				if !f.fileRow(t, e2).missing {
					t.Fatalf("%s: present after the stale scan, want it to stay missing", e2)
				}
				return
			}
			f.requireEpisodeOf(t, e2, showDir, "Show")
			f.requireEpisodeOf(t, e3, showDir, "Show")
		})
	}
}
