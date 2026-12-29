package scanner

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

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

// An unchanged show must not start FFprobe again, and one damaged episode
// must not hide the rest of its show. It takes a few seconds: each case needs
// its own scans against a migrated database.
func TestPodcastRescanProbesOnlyChangedShowsDB(t *testing.T) {
	f := newPodcastSubtreeFixture(t)
	probes := filepath.Join(filepath.Dir(f.root), "probes")
	writeFakeTool(t, f.ffprobePath, "#!/bin/sh\nfor last; do :; done\necho probe >> '"+probes+"'\n"+
		"if grep -q damaged \"$last\"; then echo 'Invalid data found' >&2; exit 1; fi\ncat \"$last\"\n")
	probed := func() int {
		t.Helper()
		log, err := os.ReadFile(probes)
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		_ = os.Remove(probes)
		return bytes.Count(log, []byte("\n"))
	}

	kept := f.addEpisode(t, "Show A", "Episode 1.mp3", "Show A", "One", "1")
	f.addEpisode(t, "Show A", "Episode 2.mp3", "Show A", "Two", "2")
	f.addEpisode(t, "Show B", "Episode 1.mp3", "Show B", "One", "1")
	f.scanFolder(t)
	if n := probed(); n != 3 {
		t.Fatalf("first scan probed %d times, want 3", n)
	}

	requireCounts(t, "unchanged library", f.scanFolder(t), 0, 0, 3, 0)
	if n := probed(); n != 0 {
		t.Fatalf("unchanged rescan probed %d times, want 0", n)
	}

	damaged := filepath.Join(f.root, "Show A", "Episode 3.mp3")
	if err := os.WriteFile(damaged, []byte("damaged"), 0o644); err != nil {
		t.Fatal(err)
	}
	added := f.addEpisode(t, "Show A", "Episode 4.mp3", "Show A", "Four", "4")
	requireCounts(t, "show with a damaged episode", f.scanFolder(t), 1, 0, 3, 0)
	if n := probed(); n != 4 {
		t.Fatalf("rescan of the changed show probed %d times, want its 4 files", n)
	}
	showA := filepath.Join(f.root, "Show A")
	f.requireEpisodeOf(t, kept, showA, "Show A")
	f.requireEpisodeOf(t, added, showA, "Show A")

	episode := func(path string) (number int, title string) {
		t.Helper()
		if err := f.pool.QueryRow(context.Background(), `SELECT e.episode_number, e.title FROM media_files mf
			JOIN episodes e ON e.content_id = mf.episode_id
			WHERE mf.file_path = $1 AND mf.missing_since IS NULL`, path).Scan(&number, &title); err != nil {
			t.Fatal(err)
		}
		return number, title
	}
	// A file without a track tag is numbered by its place in the folder. Behind
	// a new damaged file that number would not last, so the show waits.
	two := f.addEpisode(t, "Show C", "02.mp3", "Show C", "Two", "")
	three := f.addEpisode(t, "Show C", "03.mp3", "Show C", "Three", "")
	f.scanFolder(t)
	ids := [2]string{f.fileRow(t, two).episodeID, f.fileRow(t, three).episodeID}
	for _, show := range []string{"Show C", "Show D"} {
		f.addEpisode(t, show, "04.mp3", show, "Four", "")
		if err := os.WriteFile(filepath.Join(f.root, show, "01.mp3"), []byte("damaged"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	f.scanFolder(t)
	if now := [2]string{f.fileRow(t, two).episodeID, f.fileRow(t, three).episodeID}; now != ids {
		t.Fatalf("untagged episodes moved from %v to %v", ids, now)
	}
	var early int
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM media_files WHERE file_path = ANY($1)`,
		[]string{filepath.Join(f.root, "Show C", "04.mp3"), filepath.Join(f.root, "Show D", "04.mp3")}).Scan(&early); err != nil {
		t.Fatal(err)
	}
	if early != 0 {
		t.Fatalf("%d untagged episodes were numbered from behind a damaged file", early)
	}

	// An indexed episode that breaks later keeps its row and its episode,
	// even when a new file claims its number.
	if err := os.WriteFile(kept, []byte("damaged"), 0o644); err != nil {
		t.Fatal(err)
	}
	f.addEpisode(t, "Show A", "Episode 0.mp3", "Show A", "Zero", "1")
	f.scanFolder(t)
	if _, title := episode(kept); title != "One" {
		t.Fatalf("damaged file's episode is now %q, want One", title)
	}
}
