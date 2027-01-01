package scanner

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/literaryworks"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Only queries carrying this context key are measured, excluding fixture setup,
// connection initialization, assertions, and cleanup.
type bookQueryTraceKey struct{}
type bookQueryStartKey struct{}
type bookQueryStart struct {
	at       time.Time
	literary bool
}
type bookQueryCounts struct {
	mu                       sync.Mutex
	total, literary          int
	elapsed, literaryElapsed time.Duration
}
type bookQueryTracer struct{}

func (bookQueryTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if _, ok := ctx.Value(bookQueryTraceKey{}).(*bookQueryCounts); !ok {
		return ctx
	}
	return context.WithValue(ctx, bookQueryStartKey{}, bookQueryStart{time.Now(), strings.Contains(data.SQL, "literary_work")})
}
func (bookQueryTracer) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryEndData) {
	counts, ok := ctx.Value(bookQueryTraceKey{}).(*bookQueryCounts)
	if !ok {
		return
	}
	start := ctx.Value(bookQueryStartKey{}).(bookQueryStart)
	elapsed := time.Since(start.at)
	counts.mu.Lock()
	defer counts.mu.Unlock()
	counts.total++
	counts.elapsed += elapsed
	if start.literary {
		counts.literary++
		counts.literaryElapsed += elapsed
	}
}

// canonicalTestPath is path as the scanner resolves a book root.
func canonicalTestPath(t testing.TB, path string) string {
	t.Helper()
	physical, err := canonicalWalkPath(path)
	if err != nil {
		t.Fatal(err)
	}
	return physical
}

func newBookScanTestPool(t testing.TB) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.Tracer = bookQueryTracer{}
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if err := pool.Ping(context.Background()); err != nil {
		t.Fatal(err)
	}
	return pool
}
func newBookScanTestFolder(t testing.TB, pool *pgxpool.Pool, kind string) *models.MediaFolder {
	t.Helper()
	folder := &models.MediaFolder{Type: kind, Enabled: true}
	if err := pool.QueryRow(context.Background(), `INSERT INTO media_folders (type,name,enabled) VALUES ($1,'Book skip test',true) RETURNING id`, kind).Scan(&folder.ID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx := context.Background()
		// Remove works before items so no orphan test works survive the fixture.
		_, _ = pool.Exec(ctx, `DELETE FROM literary_works WHERE work_id IN (
   SELECT wi.work_id FROM literary_work_items wi JOIN media_item_libraries ml USING (content_id) WHERE ml.media_folder_id=$1)`, folder.ID)
		_, _ = pool.Exec(ctx, `DELETE FROM media_items WHERE content_id IN (SELECT content_id FROM media_item_libraries WHERE media_folder_id=$1)`, folder.ID)
		_, _ = pool.Exec(ctx, `DELETE FROM media_folders WHERE id=$1`, folder.ID)
	})
	return folder
}

// Seed unchanged files directly so a malformed file will fail loudly if the
// scanner accidentally falls through to parsing instead of skipping it.
func seedUnchangedBooks(t testing.TB, pool *pgxpool.Pool, folder *models.MediaFolder, count int) []string {
	t.Helper()
	dir := t.TempDir()
	paths := make([]string, count)
	roots := make([]string, count)
	canonicalRoots := make([]string, count)
	ids := make([]string, count)
	mtimes := make([]time.Time, count)
	for i := range count {
		ext := ".epub"
		root := dir
		if folder.Type == "audiobooks" {
			ext = ".m4b"
			root = filepath.Join(dir, fmt.Sprint(i))
			if err := os.Mkdir(root, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		paths[i] = filepath.Join(root, fmt.Sprint(i)+ext)
		if err := os.WriteFile(paths[i], []byte("book"), 0o600); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(paths[i])
		if err != nil {
			t.Fatal(err)
		}
		mtimes[i] = normalizeFileModifiedAt(info.ModTime())
		roots[i] = paths[i]
		if folder.Type == "audiobooks" {
			roots[i] = root
		}
		canonicalRoots[i], err = canonicalWalkPath(roots[i])
		if err != nil {
			t.Fatal(err)
		}
		ids[i] = fmt.Sprintf("book-skip-%d-%d", folder.ID, i)
	}
	kind := "ebook"
	if folder.Type == "audiobooks" {
		kind = "audiobook"
	}
	ctx := context.Background()
	for _, stmt := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO media_items (content_id,type,title,status,genres) SELECT id,$2,id,'local','{}'::text[] FROM unnest($1::text[]) id`, []any{ids, kind}},
		{`INSERT INTO media_item_libraries (content_id,media_folder_id) SELECT unnest($1::text[]),$2`, []any{ids, folder.ID}},
		{`INSERT INTO media_files (content_id,media_folder_id,file_path,observed_root_path,canonical_root_path,file_size,file_modified_at,group_key_version,audio_details)
    SELECT id,$1,path,root,canonical,4,mtime,$7,jsonb_build_object('version',$8::int) FROM unnest($2::text[],$3::text[],$4::text[],$5::text[],$6::timestamptz[]) AS f(id,path,root,canonical,mtime)`, []any{folder.ID, ids, paths, roots, canonicalRoots, mtimes, ebookGroupKeyVersion, models.AudioFileDetailsVersion}},
	} {
		if _, err := pool.Exec(ctx, stmt.sql, stmt.args...); err != nil {
			t.Fatal(err)
		}
	}
	return roots
}

func TestEbookScanBatchesSkipQueries(t *testing.T) {
	pool := newBookScanTestPool(t)
	folder := newBookScanTestFolder(t, pool, "ebooks")
	paths := seedUnchangedBooks(t, pool, folder, 1001)
	folder.Paths = []string{filepath.Dir(paths[0])}
	s := NewScanner(NewFileRepository(pool), "ffprobe", nil, 1, false, 0)
	s.SetLiteraryWorkLinker(literaryworks.NewService(literaryworks.NewRepository(pool)))
	counts := &bookQueryCounts{}
	ctx := context.WithValue(t.Context(), bookQueryTraceKey{}, counts)
	if _, err := s.scanEbookPaths(ctx, folder, folder.Paths, true); err != nil {
		t.Fatal(err)
	}
	t.Logf("1001 unchanged files: %d total queries, %d literary queries", counts.total, counts.literary)
	// Includes folder-level reconciliation and warnings, not just the skip check.
	// This budget leaves room for those fixed costs but rules out per-file SQL.
	if counts.total > 30 || counts.literary != 0 {
		t.Fatalf("unchanged scan: %d total queries, %d literary queries; want bounded batch queries and no literary queries", counts.total, counts.literary)
	}
}

// newAudiobookLibraryWithFiles creates an audiobook library rooted at a temp
// directory holding a copy of a real mp3 at each relative path. path maps a
// relative path to its absolute one.
func newAudiobookLibraryWithFiles(t *testing.T, pool *pgxpool.Pool, files ...string) (folder *models.MediaFolder, root string, path func(string) string) {
	t.Helper()
	folder = newBookScanTestFolder(t, pool, "audiobooks")
	root = t.TempDir()
	folder.Paths = []string{root}
	if _, err := pool.Exec(t.Context(), `INSERT INTO media_folder_paths (media_folder_id,path) VALUES ($1,$2)`, folder.ID, root); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_folder_paths WHERE media_folder_id=$1`, folder.ID)
	})
	src, err := os.ReadFile("testdata/audiobook_fixtures/multi_file/part1.mp3")
	if err != nil {
		t.Fatal(err)
	}
	path = func(rel string) string { return filepath.Join(root, rel) }
	for _, rel := range files {
		if err := os.MkdirAll(filepath.Dir(path(rel)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path(rel), src, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return folder, root, path
}

// A folder whose contents cannot all be read is held: its indexed books stay
// as they are, through the missing-file sweep, until it reads cleanly. Here
// one book has an unreadable disc, and an extras-named folder is indexed as a
// book of its own beside a disc-named folder that holds no audio and then
// cannot be read either.
func TestAudiobookUnreadableDiscKeepsIndexedBookDB(t *testing.T) {
	pool := newBookScanTestPool(t)
	folder, _, path := newAudiobookLibraryWithFiles(t, pool,
		"Author/Book/CD1/01.mp3", "Author/Book/CD2/01.mp3",
		"Author/Other/CD1/cover.jpg", "Author/Other/Extras/e.mp3")
	ctx := t.Context()
	// Empty the trash on every scan, with no grace period, so a file wrongly
	// marked missing would be deleted at once.
	s := NewScanner(NewFileRepository(pool), fakeAudiobookFFprobe(t), nil, 1, true, 0)
	snapshot := func() []string {
		t.Helper()
		// A walk failure leaves the scan's warning set; only the rows matter here.
		_, _ = s.ScanAudiobookFolder(ctx, folder, true)
		rows, err := pool.Query(ctx, `SELECT mf.file_path || ' ' || mf.content_id || ' ' || COALESCE(mf.presentation_part_index, 0) || '/' ||
			COALESCE(mf.presentation_part_total, 0) || ' ' || (mf.missing_since IS NULL) || ' ' || mf.probe_updated_at::text ||
			' member=' || EXISTS (SELECT 1 FROM media_item_libraries ml WHERE ml.content_id = mf.content_id AND ml.media_folder_id = mf.media_folder_id)
			FROM media_files mf WHERE mf.media_folder_id = $1 ORDER BY mf.file_path`, folder.ID)
		if err != nil {
			t.Fatal(err)
		}
		got, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			t.Fatal(err)
		}
		return got
	}

	indexed := snapshot()
	if len(indexed) != 3 || !strings.Contains(indexed[0], " 1/2 true ") || !strings.Contains(indexed[1], " 2/2 true ") ||
		!strings.Contains(indexed[2], "Extras/e.mp3") || !strings.Contains(indexed[2], " 0/0 true ") {
		t.Fatalf("indexed rows = %q, want both discs as parts 1/2 and 2/2, and the extras folder as a book", indexed)
	}
	// Replace each folder with a symlink to a missing target, a read failure
	// that holds even when the test runs as root, where a chmod would not.
	locked := []string{path("Author/Book/CD2"), path("Author/Other/CD1")}
	parked := t.TempDir()
	for i, dir := range locked {
		aside := filepath.Join(parked, strconv.Itoa(i))
		if err := os.Rename(dir, aside); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(parked, "missing"), dir); err != nil {
			t.Fatal(err)
		}
	}
	if got := snapshot(); !slices.Equal(got, indexed) {
		t.Errorf("with folders unreadable the indexed books changed:\n got %q\nwant %q", got, indexed)
	}
	for i, dir := range locked {
		if err := os.Remove(dir); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(filepath.Join(parked, strconv.Itoa(i)), dir); err != nil {
			t.Fatal(err)
		}
	}
	if got := snapshot(); !slices.Equal(got, indexed) {
		t.Errorf("once the folders read again the unchanged books changed:\n got %q\nwant %q", got, indexed)
	}
}

// fakeAudiobookFFprobe writes an ffprobe stand-in that reports every file as
// a one-minute mp3, so a scan runs where no ffprobe is installed.
func fakeAudiobookFFprobe(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ffprobe")
	writeFakeTool(t, path, `#!/bin/sh
cat <<'JSON'
{"format":{"format_name":"mp3","duration":"60.0","size":"1","bit_rate":"64000","tags":{"artist":"Author"}},"streams":[{"index":0,"codec_type":"audio","codec_name":"mp3","channels":2}],"chapters":[]}
JSON
`)
	return path
}

// countingAudiobookFFprobe writes an ffprobe stand-in that logs one line per
// invocation to a temp file and reports a one-minute mp3.
func countingAudiobookFFprobe(t *testing.T) (ffprobePath string, probeCount func() int) {
	t.Helper()
	dir := t.TempDir()
	logPath := filepath.Join(dir, "probes.log")
	ffprobePath = filepath.Join(dir, "ffprobe")
	writeFakeTool(t, ffprobePath, `#!/bin/sh
echo run >> '`+logPath+`'
cat <<'JSON'
{"format":{"format_name":"mp3","duration":"60.0","size":"1","bit_rate":"64000","tags":{"artist":"Author"}},"streams":[{"index":0,"codec_type":"audio","codec_name":"mp3","channels":2}],"chapters":[]}
JSON
`)
	probeCount = func() int {
		data, err := os.ReadFile(logPath)
		if err != nil {
			return 0
		}
		return strings.Count(string(data), "run")
	}
	return ffprobePath, probeCount
}

// TestAudiobookSkipBatchParityDB exercises every audiobook skip-eligibility
// condition through the batched scalar skip path against real PostgreSQL:
// single-file and loose books, multipart books with disc folders, modified and
// deleted parts, stale presentation/edition/chapters/audio_details/legacy-art
// rows, unified content identity, tag reread requests, title/status edge cases,
// book_info_files fingerprint recovery, and corrupt JSONB resilience.
func TestAudiobookSkipBatchParityDB(t *testing.T) {
	pool := newBookScanTestPool(t)
	ctx := t.Context()
	folder, root, path := newAudiobookLibraryWithFiles(t, pool,
		"Loose.mp3",
		"Author/Single/book.mp3",
		"Author/Multi/CD1/01.mp3",
		"Author/Multi/CD2/02.mp3",
		"Author/Recovery/book.mp3",
	)
	ffprobe, probeCount := countingAudiobookFFprobe(t)
	s := NewScanner(NewFileRepository(pool), ffprobe, nil, 1, false, 0)

	scan := func(step string, scanCtx context.Context) *ScanResult {
		t.Helper()
		res, err := s.ScanAudiobookFolder(scanCtx, folder, true)
		if err != nil {
			t.Fatalf("%s: ScanAudiobookFolder: %v", step, err)
		}
		if res.Errors != 0 {
			t.Fatalf("%s: ScanAudiobookFolder reported %d errors", step, res.Errors)
		}
		return res
	}
	contentIDOf := func(rel string) string {
		t.Helper()
		var id string
		if err := pool.QueryRow(ctx, `SELECT COALESCE(content_id, '') FROM media_files
			WHERE media_folder_id = $1 AND file_path = $2 AND missing_since IS NULL`, folder.ID, path(rel)).Scan(&id); err != nil {
			t.Fatalf("read content_id for %s: %v", rel, err)
		}
		return id
	}
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("exec %q: %v", sql, err)
		}
	}

	// Initial index populates all 4 books (5 files).
	initial := scan("initial", ctx)
	if initial.New != 5 {
		t.Fatalf("initial New = %d, want 5", initial.New)
	}
	probes := probeCount()
	if probes != 5 {
		t.Fatalf("initial probes = %d, want 5", probes)
	}

	// Immediate rescan skips every single-file, loose, and multipart book.
	res := scan("unchanged rescan", ctx)
	if res.Unchanged != 5 || res.New != 0 || res.Updated != 0 || probeCount() != probes {
		t.Fatalf("unchanged rescan: res=%+v probes_delta=%d; want Unchanged=5 and 0 new probes", res, probeCount()-probes)
	}

	// 1. Single-file stale presentation_kind / edition_key triggers reconcile.
	for _, tc := range []struct {
		name string
		sql  string
	}{
		{"single stale presentation_kind", `UPDATE media_files SET presentation_kind = 'multipart' WHERE media_folder_id = $1 AND file_path = $2`},
		{"single stale edition_key", `UPDATE media_files SET edition_key = 'legacy' WHERE media_folder_id = $1 AND file_path = $2`},
		{"single null content_id", `UPDATE media_files SET content_id = NULL WHERE media_folder_id = $1 AND file_path = $2`},
	} {
		exec(tc.sql, folder.ID, path("Author/Single/book.mp3"))
		before := probeCount()
		res = scan(tc.name, ctx)
		if res.Unchanged != 4 || probeCount()-before != 1 {
			t.Fatalf("%s: Unchanged=%d probes=%d, want 4 and 1", tc.name, res.Unchanged, probeCount()-before)
		}
	}

	// 2. Multipart integrity: stale part total, missing chapters, old/null
	// audio_details, legacy attached picture video, and fragmented content_id.
	otherID := fmt.Sprintf("frag-other-%d", folder.ID)
	exec(`INSERT INTO media_items (content_id, type, title, status, genres) VALUES ($1, 'audiobook', 'Other', 'local', '{}'::text[])`, otherID)
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = $1`, otherID)
	})
	for _, tc := range []struct {
		name string
		sql  string
		args []any
	}{
		{
			"multipart stale presentation_part_total",
			`UPDATE media_files SET presentation_part_total = 3 WHERE media_folder_id = $1 AND file_path = $2`,
			[]any{folder.ID, path("Author/Multi/CD2/02.mp3")},
		},
		{
			"multipart missing chapters",
			`UPDATE media_files SET chapters = '[]'::jsonb WHERE media_folder_id = $1 AND file_path = $2`,
			[]any{folder.ID, path("Author/Multi/CD2/02.mp3")},
		},
		{
			"multipart outdated audio_details",
			`UPDATE media_files SET audio_details = '{"version":0}'::jsonb WHERE media_folder_id = $1 AND file_path = $2`,
			[]any{folder.ID, path("Author/Multi/CD1/01.mp3")},
		},
		{
			"multipart corrupt non-numeric audio_details version",
			`UPDATE media_files SET audio_details = '{"version":"bad"}'::jsonb WHERE media_folder_id = $1 AND file_path = $2`,
			[]any{folder.ID, path("Author/Multi/CD1/01.mp3")},
		},
		{
			"multipart legacy attached picture video_tracks",
			`UPDATE media_files SET video_tracks = '[{"codec":" MJPEG "}]'::jsonb WHERE media_folder_id = $1 AND file_path = $2`,
			[]any{folder.ID, path("Author/Multi/CD1/01.mp3")},
		},
		{
			"multipart fragmented content_id",
			`UPDATE media_files SET content_id = $3 WHERE media_folder_id = $1 AND file_path = $2`,
			[]any{folder.ID, path("Author/Multi/CD2/02.mp3"), otherID},
		},
	} {
		exec(tc.sql, tc.args...)
		before := probeCount()
		res = scan(tc.name, ctx)
		if res.Unchanged != 3 || probeCount()-before != 2 {
			t.Fatalf("%s: Unchanged=%d probes=%d, want 3 and 2", tc.name, res.Unchanged, probeCount()-before)
		}
		if contentIDOf("Author/Multi/CD1/01.mp3") != contentIDOf("Author/Multi/CD2/02.mp3") {
			t.Fatalf("%s: multipart content_ids diverged after reconcile", tc.name)
		}
	}

	// 3. Tag reread: targeted reread only re-probes that book; library reread
	// re-probes all books.
	singleID := contentIDOf("Author/Single/book.mp3")
	before := probeCount()
	marked := WithAudiobookTagReread(ctx, singleID)
	res = scan("targeted tag reread", marked)
	if !AudiobookTagRereadDone(marked) || res.Unchanged != 4 || probeCount()-before != 1 {
		t.Fatalf("targeted tag reread: done=%t Unchanged=%d probes=%d, want true, 4, 1", AudiobookTagRereadDone(marked), res.Unchanged, probeCount()-before)
	}
	before = probeCount()
	libMarked := WithAudiobookLibraryTagReread(ctx)
	res = scan("library tag reread", libMarked)
	if AudiobookTagRereadCount(libMarked) != 4 || res.Unchanged != 0 || probeCount()-before != 5 {
		t.Fatalf("library tag reread: count=%d Unchanged=%d probes=%d, want 4, 0, 5", AudiobookTagRereadCount(libMarked), res.Unchanged, probeCount()-before)
	}

	// 4. Title / status edge cases: blank title and unmatched status force
	// reconcile; empty or matched status still skips.
	for _, tc := range []struct {
		name string
		sql  string
	}{
		{"blank title", `UPDATE media_items SET title = '   ' WHERE content_id = $1`},
		{"unmatched status", `UPDATE media_items SET status = ' Unmatched ' WHERE content_id = $1`},
	} {
		exec(tc.sql, singleID)
		before = probeCount()
		res = scan(tc.name, ctx)
		if res.Unchanged != 4 || probeCount()-before != 1 {
			t.Fatalf("%s: Unchanged=%d probes=%d, want 4 and 1", tc.name, res.Unchanged, probeCount()-before)
		}
		// Restore both title and status: filesChange keeps an edited title when
		// the files themselves still report the same title as at the last read.
		exec(`UPDATE media_items SET title = 'Single', status = 'local' WHERE content_id = $1`, singleID)
	}
	exec(`UPDATE media_items SET status = '' WHERE content_id = $1`, singleID)
	before = probeCount()
	res = scan("empty status still skips", ctx)
	if res.Unchanged != 5 || probeCount() != before {
		t.Fatalf("empty status: Unchanged=%d probes=%d, want 5 and 0", res.Unchanged, probeCount()-before)
	}

	// 5. book_info_files fingerprint recovery on an upgraded book (no stored
	// book_info_files row) with a broken info file: skips without probing and
	// records the tried fingerprint; fixing the info file triggers reconcile;
	// editing the info file afterward updates metadata without probing audio.
	recoveryRoot := path("Author/Recovery")
	exec(`DELETE FROM book_info_files WHERE media_folder_id = $1 AND root_path = $2`, folder.ID, recoveryRoot)
	infoPath := filepath.Join(recoveryRoot, "metadata.json")
	if err := os.WriteFile(infoPath, []byte(`{"title":`), 0o644); err != nil {
		t.Fatal(err)
	}
	before = probeCount()
	res = scan("broken info recovery first pass", ctx)
	if res.Unchanged != 5 || probeCount() != before {
		t.Fatalf("broken info recovery: Unchanged=%d probes=%d, want 5 and 0", res.Unchanged, probeCount()-before)
	}
	var recordedFP string
	var infoIsNull bool
	if err := pool.QueryRow(ctx, `SELECT fingerprint, info IS NULL FROM book_info_files WHERE media_folder_id = $1 AND root_path = $2`,
		folder.ID, recoveryRoot).Scan(&recordedFP, &infoIsNull); err != nil {
		t.Fatalf("read recorded book_info_files try: %v", err)
	}
	if recordedFP == "" || !infoIsNull {
		t.Fatalf("recorded book_info_files = (fp=%q, infoIsNull=%t), want non-empty fingerprint and NULL info", recordedFP, infoIsNull)
	}
	// Second scan with the same broken file still skips cleanly.
	before = probeCount()
	res = scan("broken info recovery second pass", ctx)
	if res.Unchanged != 5 || probeCount() != before {
		t.Fatalf("broken info second pass: Unchanged=%d probes=%d, want 5 and 0", res.Unchanged, probeCount()-before)
	}
	// Repairing the info file is detected via fingerprint change and reconciles.
	if err := os.WriteFile(infoPath, []byte(`{"title":"Recovered Title"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	before = probeCount()
	res = scan("repaired info file", ctx)
	if res.Unchanged != 4 || probeCount()-before != 1 {
		t.Fatalf("repaired info file: Unchanged=%d probes=%d, want 4 and 1", res.Unchanged, probeCount()-before)
	}
	var title string
	if err := pool.QueryRow(ctx, `SELECT title FROM media_items WHERE content_id = $1`, contentIDOf("Author/Recovery/book.mp3")).Scan(&title); err != nil || title != "Recovered Title" {
		t.Fatalf("after repair title=%q err=%v, want %q", title, err, "Recovered Title")
	}
	// Editing the info file again updates metadata from stored tags without
	// invoking ffprobe (reloading full rows only for this changed book).
	if err := os.WriteFile(infoPath, []byte(`{"title":"Updated Without Probe"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	before = probeCount()
	res = scan("info-only edit skips ffprobe", ctx)
	if res.Unchanged != 4 || probeCount() != before {
		t.Fatalf("info-only edit: Unchanged=%d probes=%d, want 4 and 0", res.Unchanged, probeCount()-before)
	}
	if err := pool.QueryRow(ctx, `SELECT title FROM media_items WHERE content_id = $1`, contentIDOf("Author/Recovery/book.mp3")).Scan(&title); err != nil || title != "Updated Without Probe" {
		t.Fatalf("after info-only edit title=%q err=%v, want %q", title, err, "Updated Without Probe")
	}

	// 6. Modified and deleted part files in a multipart book trigger reconcile.
	part2 := path("Author/Multi/CD2/02.mp3")
	if err := os.Chtimes(part2, time.Now(), time.Now().Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	before = probeCount()
	res = scan("modified multipart file", ctx)
	if res.Unchanged != 3 || probeCount()-before != 2 {
		t.Fatalf("modified multipart file: Unchanged=%d probes=%d, want 3 and 2", res.Unchanged, probeCount()-before)
	}
	if err := os.Remove(part2); err != nil {
		t.Fatal(err)
	}
	before = probeCount()
	res = scan("deleted multipart file", ctx)
	if res.Unchanged != 3 || probeCount()-before != 1 {
		t.Fatalf("deleted multipart file: Unchanged=%d probes=%d, want 3 and 1", res.Unchanged, probeCount()-before)
	}

	// 7. Duplicate roots spanning chunk boundaries do not duplicate loaded rows.
	dupRoots := make([]string, audiobookSkipBatchSize+2)
	for i := range dupRoots {
		dupRoots[i] = filepath.Join(root, "Author", fmt.Sprintf("missing-%d", i))
	}
	dupRoots[0] = path("Author/Single")
	dupRoots[audiobookSkipBatchSize+1] = path("Author/Single")
	loaded, err := s.fileRepo.loadAudiobookSkipState(ctx, folder.ID, dupRoots)
	if err != nil {
		t.Fatalf("loadAudiobookSkipState with duplicate roots: %v", err)
	}
	if got := len(loaded[path("Author/Single")]); got != 1 {
		t.Fatalf("duplicate root returned %d rows, want 1", got)
	}
}

type audiobookSkipBatchFailTracer struct {
	skipBatches *atomic.Int32
}

func (tr audiobookSkipBatchFailTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if strings.Contains(data.SQL, "book_info_files b") {
		tr.skipBatches.Add(1)
	}
	return ctx
}

func (audiobookSkipBatchFailTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {
}

// TestAudiobookSkipBatchReadFailureKeepsCatalogDB proves that a failed skip
// batch query (either on the first chunk or mid-scan on a later chunk) never
// treats folders as empty/new and never triggers missing-file cleanup, even
// when emptyTrashAfterScan is enabled with zero grace period.
func TestAudiobookSkipBatchReadFailureKeepsCatalogDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	basePool := newBookScanTestPool(t)
	ctx := t.Context()

	countPresent := func(folderID int) int {
		t.Helper()
		var n int
		if err := basePool.QueryRow(ctx, `SELECT count(*) FROM media_files WHERE media_folder_id = $1 AND missing_since IS NULL`, folderID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	t.Run("first batch failure keeps catalog and skips cleanup", func(t *testing.T) {
		folder := newBookScanTestFolder(t, basePool, "audiobooks")
		roots := seedUnchangedBooks(t, basePool, folder, 2)
		folder.Paths = []string{filepath.Dir(roots[0])}
		// Remove one book on disk so missing-file cleanup would mark and delete
		// it if the scan proceeded past the failed batch read.
		if err := os.RemoveAll(roots[1]); err != nil {
			t.Fatal(err)
		}

		cfg, err := pgxpool.ParseConfig(dsn)
		if err != nil {
			t.Fatal(err)
		}
		cfg.MaxConns = 1
		// Shadow book_info_files only in this session's pg_temp schema so the
		// skip batch query fails with a real Postgres error without locking any
		// shared table.
		cfg.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
			_, err := conn.Exec(ctx, `CREATE TEMP TABLE IF NOT EXISTS book_info_files (broken int)`)
			return err
		}
		failPool, err := pgxpool.NewWithConfig(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(failPool.Close)

		ffprobe, probeCount := countingAudiobookFFprobe(t)
		s := NewScanner(NewFileRepository(failPool), ffprobe, nil, 1, true, 0)
		if _, err := s.ScanAudiobookFolder(ctx, folder, true); err == nil {
			t.Fatal("ScanAudiobookFolder succeeded, want batch read error")
		}
		if got := probeCount(); got != 0 {
			t.Fatalf("failed batch read invoked ffprobe %d times; want 0 (folder must not be treated as empty)", got)
		}
		if got := countPresent(folder.ID); got != 2 {
			t.Fatalf("present files after failed batch read = %d, want 2 (cleanup must not run)", got)
		}

		// Direct per-folder fallback with nil skipState also propagates the DB
		// error rather than treating the folder as empty.
		physical := canonicalTestPath(t, roots[0])
		unchanged, err := s.audiobookFolderShouldSkip(ctx, folder, roots[0], physical, audiobookInventory{}, nil, nil)
		if err == nil || unchanged != nil {
			t.Fatalf("audiobookFolderShouldSkip(nil skipState) = (%v, %v), want (nil, error)", unchanged, err)
		}
	})

	t.Run("second batch failure after first batch succeeds skips cleanup", func(t *testing.T) {
		const totalBooks = audiobookSkipBatchSize + 5
		folder := newBookScanTestFolder(t, basePool, "audiobooks")
		roots := seedUnchangedBooks(t, basePool, folder, totalBooks)
		folder.Paths = []string{filepath.Dir(roots[0])}
		// Remove one book from disk so missing-file cleanup would delete it if
		// the scan ran cleanup after batch 2 failed.
		if err := os.RemoveAll(roots[0]); err != nil {
			t.Fatal(err)
		}

		var skipBatches atomic.Int32
		cfg, err := pgxpool.ParseConfig(dsn)
		if err != nil {
			t.Fatal(err)
		}
		cfg.MaxConns = 1
		cfg.ConnConfig.Tracer = audiobookSkipBatchFailTracer{skipBatches: &skipBatches}
		cfg.PrepareConn = func(ctx context.Context, conn *pgx.Conn) (bool, error) {
			if skipBatches.Load() >= 1 {
				if _, err := conn.Exec(ctx, `CREATE TEMP TABLE IF NOT EXISTS book_info_files (broken int)`); err != nil {
					return false, err
				}
			}
			return true, nil
		}
		failPool, err := pgxpool.NewWithConfig(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(failPool.Close)

		ffprobe, probeCount := countingAudiobookFFprobe(t)
		s := NewScanner(NewFileRepository(failPool), ffprobe, nil, 1, true, 0)
		if _, err := s.ScanAudiobookFolder(ctx, folder, true); err == nil {
			t.Fatal("ScanAudiobookFolder succeeded, want second-batch read error")
		}
		if got := skipBatches.Load(); got != 2 {
			t.Fatalf("skip batch queries attempted = %d, want 2", got)
		}
		if got := probeCount(); got != 0 {
			t.Fatalf("mid-scan batch read failure invoked ffprobe %d times; want 0", got)
		}
		if got := countPresent(folder.ID); got != totalBooks {
			t.Fatalf("present files after mid-scan batch failure = %d, want %d (cleanup must not run)", got, totalBooks)
		}
	})
}
