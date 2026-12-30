package scanner

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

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

// An unchanged show must not start FFprobe again, and one new episode must
// read only its own show.
func TestPodcastRescanProbesOnlyChangedShowsDB(t *testing.T) {
	f := newPodcastSubtreeFixture(t)
	probes := filepath.Join(filepath.Dir(f.root), "probes")
	writeFakeTool(t, f.ffprobePath, "#!/bin/sh\nfor last; do :; done\necho probe >> '"+probes+"'\ncat \"$last\"\n")
	probed := func() int {
		t.Helper()
		log, err := os.ReadFile(probes)
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		_ = os.Remove(probes)
		return bytes.Count(log, []byte("\n"))
	}

	f.addEpisode(t, "Show A", "Episode 1.mp3", "Show A", "One", "1")
	f.addEpisode(t, "Show A", "Episode 2.mp3", "Show A", "Two", "2")
	f.addEpisode(t, "Show B", "Episode 1.mp3", "Show B", "One", "1")
	f.scanFolder(t)
	if n := probed(); n != 3 {
		t.Fatalf("first scan probed %d times, want 3", n)
	}

	requireCounts(t, "unchanged library", f.scanFolder(t), 0, 0, 3, 0)
	requireCounts(t, "unchanged show", f.scanSubtree(t, filepath.Join(f.root, "Show A")), 0, 0, 2, 0)
	if n := probed(); n != 0 {
		t.Fatalf("unchanged rescans probed %d times, want 0", n)
	}

	added := f.addEpisode(t, "Show A", "Episode 3.mp3", "Show A", "Three", "3")
	requireCounts(t, "show with a new episode", f.scanFolder(t), 1, 0, 3, 0)
	if n := probed(); n != 3 {
		t.Fatalf("rescan with a new episode probed %d times, want its show's 3 files", n)
	}

	// The row of a deleted episode stays for a while. It must not have the
	// show read on every scan until then.
	if err := os.Remove(added); err != nil {
		t.Fatal(err)
	}
	requireCounts(t, "show with a deleted episode", f.scanFolder(t), 0, 0, 3, 1)
	probed()
	requireCounts(t, "show whose deleted episode is known", f.scanFolder(t), 0, 0, 3, 0)
	if n := probed(); n != 0 {
		t.Fatalf("rescan after a known deletion probed %d times, want 0", n)
	}
}

// Episodes without a track number are numbered by their place in the folder,
// and saved progress belongs to the numbered episode. A show written from an
// older listing must be read again by the next scan, although none of its
// files changed.
func TestPodcastShowWrittenFromOldListingIsReadAgainDB(t *testing.T) {
	ctx := context.Background()
	// place is an episode file's number, episode title and show title.
	type place struct {
		number         int
		episode, title string
	}
	requirePlace := func(t *testing.T, f *podcastSubtreeFixture, path string, want place) {
		t.Helper()
		var got place
		if err := f.pool.QueryRow(ctx, `SELECT e.episode_number, e.title, mi.title FROM media_files mf
			JOIN episodes e ON e.content_id = mf.episode_id JOIN media_items mi ON mi.content_id = mf.content_id
			WHERE mf.file_path = $1 AND mf.missing_since IS NULL`, path).Scan(&got.number, &got.episode, &got.title); err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Fatalf("%s is %+v, want %+v", filepath.Base(path), got, want)
		}
	}

	// overlap has a folder scan index the show after change while a full scan
	// that listed it before is still probing, then lets the full scan go on.
	overlap := func(t *testing.T, f *podcastSubtreeFixture, change func()) {
		t.Helper()
		started, resume := filepath.Join(filepath.Dir(f.root), "started"), filepath.Join(filepath.Dir(f.root), "resume")
		writeFakeTool(t, f.ffprobePath, "#!/bin/sh\nfor last; do :; done\n"+
			"if mkdir '"+started+"' 2>/dev/null; then while [ ! -e '"+resume+"' ]; do sleep 0.02; done; fi\ncat \"$last\"\n")
		t.Cleanup(func() { _ = os.WriteFile(resume, nil, 0o644) })
		done := make(chan error, 1)
		go func() {
			_, err := f.scanner.ScanFolder(ctx, f.folder)
			done <- err
		}()
		for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(5 * time.Millisecond) { //nolint:forbidigo // polls for the fake ffprobe's marker
			if _, err := os.Stat(started); err == nil {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("the full scan never probed the show")
			}
		}
		change()
		f.scanSubtree(t, filepath.Join(f.root, "Show"))
		if err := os.WriteFile(resume, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}

	t.Run("episode added while an older scan reads the show", func(t *testing.T) {
		f := newPodcastSubtreeFixture(t)
		second := f.addEpisode(t, "Show", "02.mp3", "Album two", "Two", "")
		var first string
		overlap(t, f, func() { first = f.addEpisode(t, "Show", "01.mp3", "Album one", "One", "") })
		f.scanFolder(t)
		requirePlace(t, f, first, place{1, "One", "Album one"})
		requirePlace(t, f, second, place{2, "Two", "Album one"})
	})

	t.Run("ignore rule lifted while an older scan reads the show", func(t *testing.T) {
		f := newPodcastSubtreeFixture(t)
		first := f.addEpisode(t, "Show", "01.mp3", "Album one", "One", "")
		second := f.addEpisode(t, "Show", "02.mp3", "Album two", "Two", "")
		ignore := filepath.Join(f.root, ".siloignore")
		if err := os.WriteFile(ignore, []byte("Show/01.mp3\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		overlap(t, f, func() {
			if err := os.Remove(ignore); err != nil {
				t.Fatal(err)
			}
		})
		f.scanFolder(t)
		requirePlace(t, f, first, place{1, "One", "Album one"})
		requirePlace(t, f, second, place{2, "Two", "Album one"})
	})

	t.Run("deleted episode whose row another scan already removed", func(t *testing.T) {
		f := newPodcastSubtreeFixture(t)
		first := f.addEpisode(t, "Show", "01.mp3", "Album one", "One", "")
		second := f.addEpisode(t, "Show", "02.mp3", "Album two", "Two", "")
		f.scanFolder(t)
		if err := os.Remove(first); err != nil {
			t.Fatal(err)
		}
		if _, err := f.pool.Exec(ctx, `DELETE FROM media_files WHERE file_path = $1`, first); err != nil {
			t.Fatal(err)
		}
		f.scanFolder(t)
		requirePlace(t, f, second, place{1, "Two", "Album two"})
	})

	t.Run("episode unreadable while the show is written", func(t *testing.T) {
		f := newPodcastSubtreeFixture(t)
		second := f.addEpisode(t, "Show", "02.mp3", "Album", "Two", "")
		f.scanFolder(t)

		f.addEpisode(t, "Show", "01.mp3", "Album", "One", "")
		away := filepath.Join(filepath.Dir(f.root), "away.mp3")
		cfg := f.pool.Config().Copy()
		cfg.ConnConfig.Tracer = &queryOnceHook{match: "INSERT INTO episodes", fn: func() {
			if err := os.Rename(second, away); err != nil {
				t.Error(err)
			}
		}}
		pool, err := pgxpool.NewWithConfig(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(pool.Close)
		if _, err := NewScanner(NewFileRepository(pool), f.ffprobePath, nil, 1, false, 0).ScanFolder(ctx, f.folder); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(away, second); err != nil {
			t.Fatal(err)
		}
		f.scanFolder(t)
		requirePlace(t, f, second, place{2, "Two", "Album"})
	})

	t.Run("abandoned download", func(t *testing.T) {
		f := newPodcastSubtreeFixture(t)
		second := f.addEpisode(t, "Show", "02.mp3", "Album", "Two", "")
		f.scanFolder(t)
		episodeID := f.fileRow(t, second).episodeID

		// 01.mp3 grows during each probe, as a file still being written does.
		first := f.addEpisode(t, "Show", "01.mp3", "Album", "One", "")
		writeFakeTool(t, f.ffprobePath, "#!/bin/sh\nfor last; do :; done\ncat \"$last\"\n"+
			"case \"$last\" in */01.mp3) printf ' ' >> \"$last\";; esac\n")
		f.scanFolder(t)
		if err := os.Remove(first); err != nil {
			t.Fatal(err)
		}

		f.scanFolder(t)
		requirePlace(t, f, second, place{1, "Two", "Album"})
		if got := f.fileRow(t, second).episodeID; got != episodeID {
			t.Fatalf("02.mp3 is episode %s, want its own %s, which holds its saved progress", got, episodeID)
		}
	})
}
