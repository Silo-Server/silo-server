package scanner

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// A book whose tags name no author, narrator or series takes them from its
// folders. A book indexed before the folder fallback existed gains them when
// its tags are read again, on the item it already has, and a book moved to
// another folder finds its item through the credits its folders gave it.
func TestAudiobookFolderFallbackKeepsItemDB(t *testing.T) {
	pool := newBookScanTestPool(t)
	folder := newBookScanTestFolder(t, pool, "audiobooks")
	ctx := t.Context()
	root := t.TempDir()
	folder.Paths = []string{root}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_item_roots WHERE media_folder_id=$1`, folder.ID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id IN (SELECT content_id FROM media_files WHERE media_folder_id=$1)`, folder.ID)
	})
	ffprobe := filepath.Join(t.TempDir(), "ffprobe")
	// The tags give a title and a year, and no people or series.
	writeFakeTool(t, ffprobe, "#!/bin/sh\ncat <<'JSON'\n"+
		`{"format":{"format_name":"mp3","duration":"600.0","size":"5","bit_rate":"64000","tags":{"title":"Folder Book","date":"2001"}},"streams":[{"index":0,"codec_type":"audio","codec_name":"mp3","channels":2}],"chapters":[]}`+
		"\nJSON\n")
	s := NewScanner(NewFileRepository(pool), ffprobe, nil, 1, false, 0)

	bookDir := filepath.Join(root, "Doyle, Arthur Conan", "Sherlock Holmes", "2 - Folder Book {Ann Reader}")
	writeTestFile(t, filepath.Join(bookDir, "01.mp3"), "audio")

	type state struct {
		contentID, title string
		credits          []string
		series           string
		index            float64
		books            int
	}
	read := func() state {
		t.Helper()
		var st state
		if err := pool.QueryRow(ctx, `SELECT count(DISTINCT mf.content_id) FROM media_files mf
			WHERE mf.media_folder_id = $1 AND mf.missing_since IS NULL`, folder.ID).Scan(&st.books); err != nil {
			t.Fatal(err)
		}
		if err := pool.QueryRow(ctx, `SELECT mi.content_id, mi.title, COALESCE(s.series_name, ''), COALESCE(s.series_index, 0)
			FROM media_files mf JOIN media_items mi ON mi.content_id = mf.content_id
			LEFT JOIN audiobook_series s ON s.content_id = mi.content_id
			WHERE mf.media_folder_id = $1 AND mf.missing_since IS NULL`, folder.ID).Scan(&st.contentID, &st.title, &st.series, &st.index); err != nil {
			t.Fatal(err)
		}
		people, err := s.itemRepo.GetPeople(ctx, st.contentID)
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range people {
			st.credits = append(st.credits, p.Name)
		}
		slices.Sort(st.credits)
		return st
	}
	want := func(st state, contentID, series string, index float64) {
		t.Helper()
		if st.books != 1 || (contentID != "" && st.contentID != contentID) {
			t.Errorf("books = %d on item %s, want one book on item %s", st.books, st.contentID, contentID)
		}
		if st.title != "Folder Book" || !slices.Equal(st.credits, []string{"Ann Reader", "Arthur Conan Doyle"}) ||
			st.series != series || st.index != index {
			t.Errorf("book = %q by %v in %q #%v; want \"Folder Book\" by [Ann Reader Arthur Conan Doyle] in %q #%v",
				st.title, st.credits, st.series, st.index, series, index)
		}
	}

	if _, err := s.ScanSubtree(ctx, folder, root); err != nil {
		t.Fatal(err)
	}
	first := read()
	want(first, "", "Sherlock Holmes", 2)

	// Before the fallback the scan wrote no credits and no series.
	for _, stmt := range []string{
		`DELETE FROM item_people WHERE content_id = $1`,
		`DELETE FROM audiobook_series WHERE content_id = $1`,
	} {
		if _, err := pool.Exec(ctx, stmt, first.contentID); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.ScanSubtree(WithAudiobookLibraryTagReread(ctx), folder, root); err != nil {
		t.Fatal(err)
	}
	want(read(), first.contentID, "Sherlock Holmes", 2)

	// Moved out of its series folder, the book has no series, and keeps its
	// item: its folders still name the same author and narrator.
	movedDir := filepath.Join(root, "Doyle, Arthur Conan", "Folder Book {Ann Reader}")
	if err := os.Rename(bookDir, movedDir); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ScanSubtree(ctx, folder, root); err != nil {
		t.Fatal(err)
	}
	want(read(), first.contentID, "", 0)
	var missing int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM media_files WHERE media_folder_id = $1 AND missing_since IS NOT NULL AND file_path LIKE $2`,
		folder.ID, bookDir+"%").Scan(&missing); err != nil || missing != 1 {
		t.Errorf("old path rows marked missing = %d, err %v; want 1", missing, err)
	}
}

// Every book scan restores the folder's roots. One that already names its item
// keeps its row version, one that names another item is corrected, and one that
// holds two items keeps the same owner.
func TestAudioRootRestoreLeavesCurrentRootsUnwrittenDB(t *testing.T) {
	pool := newBookScanTestPool(t)
	folder := newBookScanTestFolder(t, pool, "audiobooks")
	ctx := t.Context()
	s := NewScanner(NewFileRepository(pool), "", nil, 1, false, 0)
	prefix := t.Name() + filepath.Base(t.TempDir()) + time.Now().Format("150405.000000000")
	book, other, root := prefix+"-book", prefix+"-other", "/books/"+prefix
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_item_roots WHERE media_folder_id=$1`, folder.ID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id IN ($1, $2)`, book, other)
	})
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO media_items (content_id, type, title) VALUES ($1, 'audiobook', 'Book'), ($2, 'audiobook', 'Other')`, book, other)
	exec(`INSERT INTO media_files (media_folder_id, file_path, file_size, canonical_root_path, content_id) VALUES ($1, $2, 1024, $3, $4)`,
		folder.ID, root+"/01.mp3", root, book)
	restore := func() (contentID, version string) {
		t.Helper()
		if err := s.syncFolderScopedAudioLibraryState(ctx, folder.ID); err != nil {
			t.Fatal(err)
		}
		if err := pool.QueryRow(ctx, `SELECT content_id, xmin::text FROM media_item_roots WHERE media_folder_id = $1 AND canonical_root_path = $2`,
			folder.ID, root).Scan(&contentID, &version); err != nil {
			t.Fatal(err)
		}
		return contentID, version
	}
	owner, first := restore()
	if owner != book {
		t.Fatalf("root names %s, want %s", owner, book)
	}
	if _, again := restore(); again != first {
		t.Error("restoring a current root rewrote it")
	}
	exec(`UPDATE media_item_roots SET content_id = $2 WHERE media_folder_id = $1`, folder.ID, other)
	if owner, _ := restore(); owner != book {
		t.Errorf("a root naming another item stayed on %s", owner)
	}
	// The second item's file comes first in path order.
	exec(`INSERT INTO media_files (media_folder_id, file_path, file_size, canonical_root_path, content_id) VALUES ($1, $2, 1024, $3, $4)`,
		folder.ID, root+"/00.mp3", root, other)
	shared, sharedVersion := restore()
	if again, version := restore(); shared != book || again != book || version != sharedVersion {
		t.Errorf("a root holding two items names %s, then %s (rewritten: %v); want %s kept", shared, again, version != sharedVersion, book)
	}
}
