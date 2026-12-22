package scanner

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestRootCoverageClauses(t *testing.T) {
	t.Parallel()

	const moviesRoot = "/mnt/movies"
	clauses, args := rootCoverageClauses([]string{moviesRoot, "/mnt/tv_shows"}, 3)
	if len(clauses) != 2 {
		t.Fatalf("clauses len = %d, want 2 (%v)", len(clauses), clauses)
	}
	// Each root's clause binds its own pair of arguments, numbered from firstArg.
	for i, placeholders := range [][]string{{"$3", "$4"}, {"$5", "$6"}} {
		for _, placeholder := range placeholders {
			if !strings.Contains(clauses[i], placeholder) {
				t.Fatalf("clauses[%d] = %q, want it to bind %s", i, clauses[i], placeholder)
			}
		}
	}

	want := []any{moviesRoot, moviesRoot + "/%", "/mnt/tv_shows", `/mnt/tv\_shows/%`}
	if len(args) != len(want) {
		t.Fatalf("args = %v, want %v", args, want)
	}
	for i := range want {
		if args[i] != want[i] {
			t.Fatalf("args[%d] = %v, want %v", i, args[i], want[i])
		}
	}

	// The prefix pattern must end with a separator so a sibling root sharing a
	// string prefix (/mnt/movies2) can never match /mnt/movies.
	pattern, ok := args[1].(string)
	if !ok || !strings.HasSuffix(pattern, string(filepath.Separator)+"%") {
		t.Fatalf("prefix pattern %v does not enforce a path separator boundary", args[1])
	}

	if clauses, args := rootCoverageClauses(nil, 1); len(clauses) != 0 || len(args) != 0 {
		t.Fatalf("rootCoverageClauses(nil) = %v, %v; want empty", clauses, args)
	}
}

func newScannerTestPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatalf("connect test database: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func seedDeadRootTestFolder(t *testing.T, pool *pgxpool.Pool, folderType, name string) int {
	t.Helper()
	ctx := context.Background()
	var folderID int
	if err := pool.QueryRow(ctx,
		`INSERT INTO media_folders (type, name, enabled) VALUES ($1, $2, true) RETURNING id`,
		folderType, name,
	).Scan(&folderID); err != nil {
		t.Fatalf("seed folder: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, `DELETE FROM media_files WHERE media_folder_id = $1`, folderID)
		_, _ = pool.Exec(ctx, `DELETE FROM media_folders WHERE id = $1`, folderID)
	})
	return folderID
}

// TestCollectLogicalFilePathsReportsUnreadableEntries covers Codex review
// finding #3 on PR #472: the video walk swallowed per-entry read failures and
// reported no signal, so a mount dying partway through traversal produced a
// short file list indistinguishable from a large deletion.
func TestCollectLogicalFilePathsReportsUnreadableEntries(t *testing.T) {
	t.Parallel()

	if os.Geteuid() == 0 {
		t.Skip("running as root: permission bits do not deny access")
	}

	root := t.TempDir()
	readable := filepath.Join(root, "Alpha (2020)")
	if err := os.MkdirAll(readable, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(readable, "Alpha (2020).mkv"), []byte("x"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}

	// A subtree the walk cannot read stands in for the portion of a tree that
	// becomes unreachable when a mount dies mid-traversal.
	blocked := filepath.Join(root, "Beta (2021)")
	if err := os.MkdirAll(blocked, 0o755); err != nil {
		t.Fatalf("mkdir blocked: %v", err)
	}
	if err := os.WriteFile(filepath.Join(blocked, "Beta (2021).mkv"), []byte("x"), 0o644); err != nil {
		t.Fatalf("write blocked: %v", err)
	}
	if err := os.Chmod(blocked, 0o000); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(blocked, 0o755) })

	files, walkFailures, err := collectLogicalFilePaths(t.Context(), []string{root}, "movies", nil)
	if err != nil {
		t.Fatalf("collectLogicalFilePaths: %v", err)
	}
	if len(walkFailures) != 1 {
		t.Fatalf("walkFailures = %v, want exactly the unreadable subtree; a partial listing "+
			"would otherwise be treated as an authoritative inventory", walkFailures)
	}
	// The failure is scoped to the subtree that could not be read, not to the
	// library root — otherwise one permanently broken entry would suppress
	// missing-file reconciliation for the whole root on every future scan.
	if walkFailures[0] != blocked {
		t.Fatalf("walkFailures[0] = %q, want the blocked subtree %q", walkFailures[0], blocked)
	}
	if walkFailures[0] == root {
		t.Fatal("failure was recorded against the library root; protection must be scoped to the subtree")
	}
	// The readable file is still found — one bad subtree must not abort the walk.
	if len(files) != 1 {
		t.Fatalf("files = %v, want just the readable one", files)
	}
}

// A subtree scan scoped to a folder that was deleted must see an empty scope,
// not an unreadable one, as long as its library root is still there: the full
// library scan already reconciles the same deletion. Anything that is not a
// confirmed absence under a reachable root stays a walk failure.
func TestCollectLogicalFilePathsVanishedScopeRoot(t *testing.T) {
	t.Parallel()

	library := t.TempDir()
	if err := os.WriteFile(filepath.Join(library, "Other (2002).mkv"), []byte("x"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	dangling := filepath.Join(library, "Linked (2003)")
	if err := os.Symlink(filepath.Join(library, "nowhere"), dangling); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	goneRoot := filepath.Join(t.TempDir(), "unmounted")

	cases := []struct {
		name         string
		scope        string
		libraryRoot  string
		wantFailures int
	}{
		{"deleted folder under reachable root", filepath.Join(library, "Harry Test (2001)"), library, 0},
		{"deleted folder whose parent is gone too", filepath.Join(library, "Show", "Season 01"), library, 1},
		{"library root itself is gone", filepath.Join(goneRoot, "Harry Test (2001)"), goneRoot, 1},
		{"scope is the library root", goneRoot, goneRoot, 1},
		{"dangling symlink scope", dangling, library, 1},
		{"scope below a dangling symlink", filepath.Join(dangling, "Season 01"), library, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			files, walkFailures, err := collectLogicalFilePaths(t.Context(), []string{tc.scope}, "movies", []string{tc.libraryRoot})
			if err != nil {
				t.Fatalf("collectLogicalFilePaths: %v", err)
			}
			if len(files) != 0 {
				t.Fatalf("files = %v, want none", files)
			}
			if len(walkFailures) != tc.wantFailures {
				t.Fatalf("walkFailures = %v, want %d", walkFailures, tc.wantFailures)
			}
		})
	}
}

// Only a confirmed absence makes a vanished scope empty: a scope the scanner
// cannot even stat (permission denied here, EIO or a hung mount in the field)
// stays protected.
func TestCollectLogicalFilePathsUnstattableScopeRootStaysAFailure(t *testing.T) {
	t.Parallel()

	if os.Geteuid() == 0 {
		t.Skip("running as root: permission bits do not deny access")
	}
	library := t.TempDir()
	blocked := filepath.Join(library, "Blocked")
	if err := os.MkdirAll(filepath.Join(blocked, "Movie (2001)"), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.Chmod(blocked, 0o000); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(blocked, 0o755) })

	_, walkFailures, err := collectLogicalFilePaths(t.Context(), []string{filepath.Join(blocked, "Movie (2001)")}, "movies", []string{library})
	if err != nil {
		t.Fatalf("collectLogicalFilePaths: %v", err)
	}
	if len(walkFailures) != 1 {
		t.Fatalf("walkFailures = %v, want the unstattable scope", walkFailures)
	}
}

// TestScanSubtreeReconcilesDeletedTitleFolderDB covers a movie folder deleted
// under a reachable library root: the realtime monitor's subtree scan of the
// vanished folder must retire the title like a full library scan does, not
// protect it as unreadable and raise a partial-scan warning.
func TestScanSubtreeReconcilesDeletedTitleFolderDB(t *testing.T) {
	pool := newScannerTestPool(t)
	ctx := t.Context()
	root := t.TempDir()
	folderID := seedDeadRootTestFolder(t, pool, "movies", fmt.Sprintf("vanished-scope-%d", time.Now().UnixNano()))
	folder := &models.MediaFolder{ID: folderID, Type: "movies", Paths: []string{root}}
	repo := NewFileRepository(pool)
	s := NewScanner(repo, "", nil, 2, false, time.Hour)

	titleDir := filepath.Join(root, "Harry Test (2001)")
	titleFile := filepath.Join(titleDir, "Harry Test (2001).mkv")
	writeRelinkTestMedia(t, titleFile, 1)
	writeRelinkTestMedia(t, filepath.Join(root, "Keeper (2010)", "Keeper (2010).mkv"), 9)
	if _, err := s.ScanFolder(ctx, folder); err != nil {
		t.Fatalf("first scan: %v", err)
	}

	contentID := fmt.Sprintf("movie-vanished-scope-%d", folderID)
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_item_libraries WHERE content_id = $1`, contentID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = $1`, contentID)
	})
	if _, err := pool.Exec(ctx, `
		INSERT INTO media_items (content_id, type, title, status, genres)
		VALUES ($1, 'movie', 'Harry Test', 'matched', '{}'::text[])`, contentID); err != nil {
		t.Fatalf("seed item: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE media_files SET content_id = $1 WHERE file_path = $2`, contentID, titleFile); err != nil {
		t.Fatalf("link file: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, contentID, folderID); err != nil {
		t.Fatalf("seed membership: %v", err)
	}

	if err := os.RemoveAll(titleDir); err != nil {
		t.Fatalf("remove title folder: %v", err)
	}
	if _, err := s.ScanSubtree(ctx, folder, titleDir); err != nil {
		t.Fatalf("subtree scan: %v", err)
	}

	var missing bool
	if err := pool.QueryRow(ctx, `SELECT missing_since IS NOT NULL FROM media_files WHERE file_path = $1`, titleFile).Scan(&missing); err != nil {
		t.Fatalf("read file row: %v", err)
	}
	if !missing {
		t.Fatal("the deleted folder's file was not marked missing")
	}
	var memberships int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM media_item_libraries WHERE content_id = $1`, contentID).Scan(&memberships); err != nil {
		t.Fatalf("count memberships: %v", err)
	}
	if memberships != 0 {
		t.Fatalf("title still has %d library memberships after its folder was deleted", memberships)
	}
	warning, err := catalog.NewFolderRepository(pool).GetScanWarning(ctx, folderID)
	if err != nil {
		t.Fatalf("read scan warning: %v", err)
	}
	if warning.Code != nil {
		t.Fatalf("scan warning = %q, want none", *warning.Code)
	}
}

// TestScanFolderEmptyRootKeepsCatalogedFilesDB covers a full scan of a library
// with two configured roots when one root becomes an empty directory (the bare
// mountpoint of a dropped drive). The files cataloged under it must not be
// marked missing and the root must be reported as suspect, while the other
// root keeps scanning normally.
func TestScanFolderEmptyRootKeepsCatalogedFilesDB(t *testing.T) {
	pool := newScannerTestPool(t)
	ctx := t.Context()
	droppedRoot := t.TempDir()
	liveRoot := t.TempDir()
	folderID := seedDeadRootTestFolder(t, pool, "movies", fmt.Sprintf("empty-root-%d", time.Now().UnixNano()))
	folder := &models.MediaFolder{ID: folderID, Type: "movies", Paths: []string{droppedRoot, liveRoot}}
	s := NewScanner(NewFileRepository(pool), "", nil, 2, false, time.Hour)

	droppedFile := filepath.Join(droppedRoot, "Dropped (2001)", "Dropped (2001).mkv")
	liveGone := filepath.Join(liveRoot, "Gone (2002)", "Gone (2002).mkv")
	liveKept := filepath.Join(liveRoot, "Kept (2003)", "Kept (2003).mkv")
	writeRelinkTestMedia(t, droppedFile, 1)
	writeRelinkTestMedia(t, liveGone, 2)
	writeRelinkTestMedia(t, liveKept, 3)
	if _, err := s.ScanFolder(ctx, folder); err != nil {
		t.Fatalf("first scan: %v", err)
	}

	if err := os.RemoveAll(filepath.Join(droppedRoot, "Dropped (2001)")); err != nil {
		t.Fatalf("empty the dropped root: %v", err)
	}
	if err := os.RemoveAll(filepath.Join(liveRoot, "Gone (2002)")); err != nil {
		t.Fatalf("remove a title from the live root: %v", err)
	}
	result, err := s.ScanFolder(ctx, folder)
	if err != nil {
		t.Fatalf("second scan: %v", err)
	}

	if len(result.SuspectEmptyRoots) != 1 || filepath.Clean(result.SuspectEmptyRoots[0]) != filepath.Clean(droppedRoot) {
		t.Fatalf("SuspectEmptyRoots = %v, want only the emptied root", result.SuspectEmptyRoots)
	}
	for _, tc := range []struct {
		name        string
		path        string
		wantMissing bool
	}{
		{"file under the emptied root", droppedFile, false},
		{"file removed under the live root", liveGone, true},
		{"file kept under the live root", liveKept, false},
	} {
		var missing bool
		if err := pool.QueryRow(ctx, `SELECT missing_since IS NOT NULL FROM media_files WHERE file_path = $1`, tc.path).Scan(&missing); err != nil {
			t.Fatalf("%s: read file row: %v", tc.name, err)
		}
		if missing != tc.wantMissing {
			t.Fatalf("%s: marked missing = %v, want %v", tc.name, missing, tc.wantMissing)
		}
	}
}

// TestListRootsWithCatalogedFilesDB pins which roots count as holding
// cataloged files: a file at or under the root, present or marked missing,
// and nothing that only shares a string prefix with it. Roots come back in
// input order.
func TestListRootsWithCatalogedFilesDB(t *testing.T) {
	pool := newScannerTestPool(t)
	ctx := t.Context()
	// media_files.file_path is unique across folders, so the paths carry a
	// per-run prefix.
	lib := fmt.Sprintf("/cataloged-roots-%d", time.Now().UnixNano())
	folderID := seedDeadRootTestFolder(t, pool, "movies", lib)
	for _, file := range []struct {
		path    string
		missing bool
	}{
		{lib + "/live/Movie (2001)/Movie (2001).mkv", false},
		{lib + "/gone/Movie (2002).mkv", true},
		{lib + "/movies2/Movie (2003).mkv", false},
		{lib + "/100%_done/Movie (2004).mkv", false},
		{lib + "/file.mkv", false},
	} {
		if _, err := pool.Exec(ctx, `
			INSERT INTO media_files (media_folder_id, file_path, file_size, missing_since)
			VALUES ($1, $2, 1, CASE WHEN $3 THEN now() END)`, folderID, file.path, file.missing); err != nil {
			t.Fatalf("seed %s: %v", file.path, err)
		}
	}

	roots := []string{lib + "/gone", lib + "/empty", lib + "/movies", lib + "/live/", lib + "/100%_done", lib + "/100x_done", lib + "/100%", lib + "/file.mkv", lib + "/f"}
	got, err := NewFileRepository(pool).ListRootsWithCatalogedFiles(ctx, folderID, roots)
	if err != nil {
		t.Fatalf("ListRootsWithCatalogedFiles: %v", err)
	}
	want := []string{lib + "/gone", lib + "/live/", lib + "/100%_done", lib + "/file.mkv"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("roots with cataloged files = %q, want %q", got, want)
	}
}

// TestScopedScanAudiobookVanishedBookUnderOfflineRootDB covers a scoped scan of
// a deleted book: its folder, or one file. Under a library root that still has
// entries the book's files are reconciled; under a configured root that is now
// an empty directory (a lost mount leaving its mountpoint) or gone they must
// stay untouched. The file scan then fails, as it cannot tell what happened to
// the one file it was asked about.
func TestScopedScanAudiobookVanishedBookUnderOfflineRootDB(t *testing.T) {
	pool := newScannerTestPool(t)
	for _, tc := range []struct {
		name        string
		fileScan    bool
		rootIsEmpty bool
		rootIsGone  bool
		wantMissing bool
	}{
		{name: "root still has other entries", wantMissing: true},
		{name: "configured root is empty", rootIsEmpty: true},
		{name: "configured root is gone", rootIsGone: true},
		{name: "file scan, root still has other entries", fileScan: true, wantMissing: true},
		{name: "file scan, configured root is empty", fileScan: true, rootIsEmpty: true},
		{name: "file scan, configured root is gone", fileScan: true, rootIsGone: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			root := t.TempDir()
			switch {
			case tc.rootIsGone:
				root = filepath.Join(root, "unmounted")
			case !tc.rootIsEmpty:
				if err := os.Mkdir(filepath.Join(root, "Other Author"), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			folderID := seedDeadRootTestFolder(t, pool, "audiobooks", fmt.Sprintf("vanished-book-%d", time.Now().UnixNano()))
			folder := &models.MediaFolder{ID: folderID, Type: "audiobooks", Paths: []string{root}}
			bookDir := filepath.Join(root, "Gone Book")
			bookFile := filepath.Join(bookDir, "part.m4b")
			contentID := fmt.Sprintf("audiobook-vanished-%d", folderID)
			t.Cleanup(func() {
				_, _ = pool.Exec(context.Background(), `DELETE FROM media_item_libraries WHERE content_id = $1`, contentID)
				_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = $1`, contentID)
			})
			for _, stmt := range []struct {
				sql  string
				args []any
			}{
				{`INSERT INTO media_items (content_id, type, title, status, genres) VALUES ($1, 'audiobook', 'Gone Book', 'local', '{}'::text[])`, []any{contentID}},
				{`INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, []any{contentID, folderID}},
				{`INSERT INTO media_files (content_id, media_folder_id, file_path, observed_root_path, canonical_root_path, file_size, file_modified_at)
				  VALUES ($1, $2, $3, $4, $4, 4, now())`, []any{contentID, folderID, bookFile, bookDir}},
			} {
				if _, err := pool.Exec(ctx, stmt.sql, stmt.args...); err != nil {
					t.Fatalf("seed: %v", err)
				}
			}

			s := NewScanner(NewFileRepository(pool), "", nil, 2, false, time.Hour)
			if tc.fileScan {
				if err := s.ScanFile(ctx, bookFile, folder); (err == nil) != tc.wantMissing {
					t.Fatalf("file scan error = %v, want failure = %v", err, !tc.wantMissing)
				}
			} else if _, err := s.ScanSubtree(ctx, folder, bookDir); err != nil {
				t.Fatalf("subtree scan: %v", err)
			}

			var missing bool
			if err := pool.QueryRow(ctx, `SELECT missing_since IS NOT NULL FROM media_files WHERE file_path = $1`, bookFile).Scan(&missing); err != nil {
				t.Fatalf("read file row: %v", err)
			}
			if missing != tc.wantMissing {
				t.Fatalf("file marked missing = %v, want %v", missing, tc.wantMissing)
			}
			var memberships int
			if err := pool.QueryRow(ctx, `SELECT count(*) FROM media_item_libraries WHERE content_id = $1`, contentID).Scan(&memberships); err != nil {
				t.Fatalf("count memberships: %v", err)
			}
			if kept := memberships > 0; kept == tc.wantMissing {
				t.Fatalf("library memberships = %d, want kept = %v", memberships, !tc.wantMissing)
			}
		})
	}
}

// TestScanBookFolderKeepsBooksUnderEmptyRootDB covers a full scan of a
// two-root audiobook or ebook library where one root is reachable but empty (a
// lost mount leaving its mountpoint) while the catalog still has a book there.
// The scan must keep that book until the operator confirms the cleanup, as its
// dead_root warning says, and remove it once they have.
func TestScanBookFolderKeepsBooksUnderEmptyRootDB(t *testing.T) {
	pool := newScannerTestPool(t)
	ffprobe := filepath.Join(t.TempDir(), "ffprobe")
	writeFakeTool(t, ffprobe, `#!/bin/sh
cat <<'JSON'
{"format":{"format_name":"mov,mp4,m4a","duration":"3600.0","size":"1","bit_rate":"64000","tags":{"title":"Present Book","artist":"Present Author","date":"2020"}},"streams":[{"index":0,"codec_type":"audio","codec_name":"aac","channels":2}],"chapters":[]}
JSON
`)
	// Root A holds a readable book, so the scan is not wholly empty; root B is
	// an empty directory with a cataloged book under it. Paths are relative to
	// those roots.
	for _, bk := range []struct {
		kind, itemType         string
		presentFile            string
		lostFile, lostObserved string
		presentContent         func(*testing.T) []byte
		scan                   func(context.Context, *Scanner, *models.MediaFolder) error
	}{
		{
			kind: "audiobooks", itemType: "audiobook",
			presentFile: "Present Author/Present Book/part.m4b",
			lostFile:    "Lost Book/part.m4b", lostObserved: "Lost Book",
			presentContent: func(*testing.T) []byte { return []byte("x") },
			scan: func(ctx context.Context, s *Scanner, f *models.MediaFolder) error {
				_, err := s.ScanAudiobookFolder(ctx, f, true)
				return err
			},
		},
		{
			kind: "ebooks", itemType: "ebook",
			presentFile: "Present Book.epub",
			lostFile:    "Lost Book.epub", lostObserved: "Lost Book.epub",
			presentContent: func(t *testing.T) []byte {
				data, err := os.ReadFile(writeTestEPUB(t, nil))
				if err != nil {
					t.Fatal(err)
				}
				return data
			},
			scan: func(ctx context.Context, s *Scanner, f *models.MediaFolder) error {
				_, err := s.ScanEbookFolder(ctx, f)
				return err
			},
		},
	} {
		for _, tc := range []struct {
			name        string
			confirmed   bool
			wantKept    bool
			wantWarning string
		}{
			{"cleanup not confirmed", false, true, "dead_root"},
			{"cleanup confirmed", true, false, ""},
		} {
			t.Run(bk.kind+"/"+tc.name, func(t *testing.T) {
				ctx := t.Context()
				rootA, rootB := t.TempDir(), t.TempDir()
				folderID := seedDeadRootTestFolder(t, pool, bk.kind, fmt.Sprintf("empty-root-full-%d", time.Now().UnixNano()))
				folder := &models.MediaFolder{ID: folderID, Type: bk.kind, Paths: []string{rootA, rootB}}
				s := NewScanner(NewFileRepository(pool), ffprobe, nil, 2, false, time.Hour)

				presentFile := filepath.Join(rootA, bk.presentFile)
				if err := os.MkdirAll(filepath.Dir(presentFile), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(presentFile, bk.presentContent(t), 0o644); err != nil {
					t.Fatal(err)
				}
				itemType := bk.itemType
				bookFile := filepath.Join(rootB, bk.lostFile)
				observedRoot := filepath.Join(rootB, bk.lostObserved)
				contentID := fmt.Sprintf("%s-empty-root-%d", itemType, folderID)
				t.Cleanup(func() {
					_, _ = pool.Exec(context.Background(), `DELETE FROM media_item_libraries WHERE media_folder_id = $1`, folderID)
					_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id IN (SELECT content_id FROM media_files WHERE media_folder_id = $1) OR content_id = $2`, folderID, contentID)
				})
				for _, stmt := range []struct {
					sql  string
					args []any
				}{
					{`INSERT INTO media_items (content_id, type, title, status, genres) VALUES ($1, $2, 'Lost Book', 'local', '{}'::text[])`, []any{contentID, itemType}},
					{`INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, []any{contentID, folderID}},
					{`INSERT INTO media_files (content_id, media_folder_id, file_path, observed_root_path, canonical_root_path, file_size, file_modified_at)
					  VALUES ($1, $2, $3, $4, $4, 4, now())`, []any{contentID, folderID, bookFile, observedRoot}},
					{`UPDATE media_folders SET allow_empty_cleanup_once = $2 WHERE id = $1`, []any{folderID, tc.confirmed}},
				} {
					if _, err := pool.Exec(ctx, stmt.sql, stmt.args...); err != nil {
						t.Fatalf("seed: %v", err)
					}
				}

				if err := bk.scan(ctx, s, folder); err != nil {
					t.Fatalf("full scan: %v", err)
				}

				requireEmptyRootBookState(t, pool, folderID, contentID, bookFile, tc.wantKept, tc.wantWarning)
			})
		}
	}
}

// requireEmptyRootBookState checks the book under the empty root after the
// full scan: whether its file and library membership were kept, and the
// library's scan warning code ("" for none).
func requireEmptyRootBookState(t *testing.T, pool *pgxpool.Pool, folderID int, contentID, bookFile string, wantKept bool, wantWarning string) {
	t.Helper()
	ctx := t.Context()
	var missing bool
	if err := pool.QueryRow(ctx, `SELECT missing_since IS NOT NULL FROM media_files WHERE file_path = $1`, bookFile).Scan(&missing); err != nil {
		t.Fatalf("read file row: %v", err)
	}
	if missing == wantKept {
		t.Fatalf("file marked missing = %v, want %v", missing, !wantKept)
	}
	var memberships int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM media_item_libraries WHERE content_id = $1`, contentID).Scan(&memberships); err != nil {
		t.Fatalf("count memberships: %v", err)
	}
	if kept := memberships > 0; kept != wantKept {
		t.Fatalf("library memberships = %d, want kept = %v", memberships, wantKept)
	}
	warning, err := catalog.NewFolderRepository(pool).GetScanWarning(ctx, folderID)
	if err != nil {
		t.Fatalf("read scan warning: %v", err)
	}
	got := ""
	if warning.Code != nil {
		got = *warning.Code
	}
	if got != wantWarning {
		t.Fatalf("scan warning = %q, want %q", got, wantWarning)
	}
}

// TestScanSubtreeAudiobookRenameKeepsBookDB covers a monitored rename of a
// tagged book folder to a name that sorts later, so the old path is scanned
// first and reconciled as deleted. The removal grace must hold the book until
// the new path's scan matches it, keeping its content ID and added date.
// addAudiobookTestCredit adds one credit to an item, keeping its others.
func addAudiobookTestCredit(t *testing.T, s *Scanner, contentID, name string, kind models.PersonKind) {
	t.Helper()
	ctx := t.Context()
	people, err := s.itemRepo.GetPeople(ctx, contentID)
	if err != nil {
		t.Fatalf("read credits: %v", err)
	}
	personID, err := s.personRepo.FindOrCreate(ctx, models.Person{Name: name})
	if err != nil {
		t.Fatalf("create person: %v", err)
	}
	people = append(people, models.ItemPerson{Person: models.Person{ID: personID}, Kind: kind, SortOrder: len(people)})
	if err := s.itemRepo.ReplacePeople(ctx, contentID, people); err != nil {
		t.Fatalf("add credit: %v", err)
	}
}

// A second copy of a recording while the first is still on disk is its own
// item, whatever order the scan reaches them in.
func TestScanAudiobookSecondCopyIsItsOwnItemDB(t *testing.T) {
	pool := newScannerTestPool(t)
	ctx := t.Context()
	root := t.TempDir()
	ffprobe := filepath.Join(t.TempDir(), "ffprobe")
	writeFakeTool(t, ffprobe, `#!/bin/sh
cat <<'JSON'
{"format":{"format_name":"mov,mp4,m4a","duration":"3600.0","size":"1","bit_rate":"64000","tags":{"title":"Copied Book","artist":"Copy Author","narrator":"Copy Narrator","date":"2020"}},"streams":[{"index":0,"codec_type":"audio","codec_name":"aac","channels":2}],"chapters":[]}
JSON
`)
	folderID := seedDeadRootTestFolder(t, pool, "audiobooks", fmt.Sprintf("copied-book-%d", time.Now().UnixNano()))
	folder := &models.MediaFolder{ID: folderID, Type: "audiobooks", Paths: []string{root}}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id IN (SELECT content_id FROM media_files WHERE media_folder_id = $1)`, folderID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_item_libraries WHERE media_folder_id = $1`, folderID)
	})
	firstDir := filepath.Join(root, "Copy Author", "Copied Book")
	secondDir := filepath.Join(root, "Copy Author", "Copied Book (copy)")
	for _, dir := range []string{firstDir, secondDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "part.m4b"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	s := NewScanner(NewFileRepository(pool), ffprobe, nil, 2, false, time.Hour)
	if _, err := s.ScanSubtree(ctx, folder, firstDir); err != nil {
		t.Fatalf("first copy scan: %v", err)
	}
	if _, err := s.ScanSubtree(ctx, folder, secondDir); err != nil {
		t.Fatalf("second copy scan: %v", err)
	}
	var items int
	if err := pool.QueryRow(ctx, `SELECT count(DISTINCT content_id) FROM media_files WHERE media_folder_id = $1 AND missing_since IS NULL`, folderID).Scan(&items); err != nil {
		t.Fatalf("count items: %v", err)
	}
	if items != 2 {
		t.Fatalf("items for two copies on disk = %d, want 2", items)
	}
}

func TestScanSubtreeAudiobookRenameKeepsBookDB(t *testing.T) {
	pool := newScannerTestPool(t)
	ctx := t.Context()
	root := t.TempDir()
	ffprobe := filepath.Join(t.TempDir(), "ffprobe")
	writeFakeTool(t, ffprobe, `#!/bin/sh
cat <<'JSON'
{"format":{"format_name":"mov,mp4,m4a","duration":"3600.0","size":"1","bit_rate":"64000","tags":{"title":"Kept Book","artist":"Kept Author","narrator":"Kept Narrator","date":"2020"}},"streams":[{"index":0,"codec_type":"audio","codec_name":"aac","channels":2}],"chapters":[]}
JSON
`)
	folderID := seedDeadRootTestFolder(t, pool, "audiobooks", fmt.Sprintf("renamed-book-%d", time.Now().UnixNano()))
	folder := &models.MediaFolder{ID: folderID, Type: "audiobooks", Paths: []string{root}}
	oldDir := filepath.Join(root, "Kept Author", "Kept Book")
	newDir := filepath.Join(root, "Kept Author", "Kept Book (Unabridged)")
	if err := os.MkdirAll(oldDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(oldDir, "part.m4b"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	s := NewScanner(NewFileRepository(pool), ffprobe, nil, 2, false, time.Hour)
	if _, err := s.ScanAudiobookFolder(ctx, folder, true); err != nil {
		t.Fatalf("initial scan: %v", err)
	}
	const bookQuery = `
		SELECT mf.content_id, mil.first_seen_at FROM media_files mf
		JOIN media_item_libraries mil ON mil.content_id = mf.content_id AND mil.media_folder_id = mf.media_folder_id
		WHERE mf.media_folder_id = $1 AND mf.file_path = $2`
	var contentID string
	var firstSeen time.Time
	if err := pool.QueryRow(ctx, bookQuery, folderID, filepath.Join(oldDir, "part.m4b")).Scan(&contentID, &firstSeen); err != nil {
		t.Fatalf("read indexed book: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_item_libraries WHERE media_folder_id = $1`, folderID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id IN (SELECT content_id FROM media_files WHERE media_folder_id = $1) OR content_id = $2`, folderID, contentID)
	})

	// A provider match stores fuller credits than the tags; the renamed
	// folder must still find its item.
	addAudiobookTestCredit(t, s, contentID, "Provider Narrator", models.PersonKindNarrator)

	if err := os.Rename(oldDir, newDir); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ScanSubtree(ctx, folder, oldDir); err != nil {
		t.Fatalf("old path scan: %v", err)
	}
	var memberships int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM media_item_libraries WHERE content_id = $1`, contentID).Scan(&memberships); err != nil {
		t.Fatalf("count memberships: %v", err)
	}
	if memberships != 0 {
		t.Fatalf("memberships after the old path's scan = %d, want 0 (hidden while held)", memberships)
	}
	if _, err := s.ScanSubtree(ctx, folder, newDir); err != nil {
		t.Fatalf("new path scan: %v", err)
	}

	var renamedID string
	var renamedFirstSeen time.Time
	if err := pool.QueryRow(ctx, bookQuery, folderID, filepath.Join(newDir, "part.m4b")).Scan(&renamedID, &renamedFirstSeen); err != nil {
		t.Fatalf("read renamed book: %v", err)
	}
	if renamedID != contentID {
		t.Fatalf("renamed book content id = %s, want %s", renamedID, contentID)
	}
	if !renamedFirstSeen.Equal(firstSeen) {
		t.Fatalf("renamed book first_seen_at = %v, want %v", renamedFirstSeen, firstSeen)
	}
}
