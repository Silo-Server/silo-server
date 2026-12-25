package scanner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/bookworks"
	"github.com/Silo-Server/silo-server/internal/catalog"
)

// A book has no file of its own, so every cleanup that removes items without
// files would take it, and its favorites with it. It must outlive full scans,
// scoped scans, the loss of one edition and the removal grace, and go only
// with its last edition.
func TestBookOutlivesScansUntilItsLastEditionDB(t *testing.T) {
	pool := newBookScanTestPool(t)
	folder, root, path := newAudiobookLibraryWithFiles(t, pool, "Author/Book One/a.mp3", "Author/Book Two/b.mp3")
	ctx := t.Context()
	newScanner := func(grace time.Duration) *Scanner {
		s := NewScanner(NewFileRepository(pool), fakeAudiobookFFprobe(t), nil, 1, true, grace)
		s.SetLiteraryWorkLinker(bookworks.NewService(pool))
		return s
	}
	scan := func(s *Scanner, full bool, roots ...string) {
		t.Helper()
		if len(roots) == 0 {
			roots = folder.Paths
		}
		if _, err := s.scanAudiobookPaths(ctx, folder, roots, full, false, "", ""); err != nil {
			t.Fatal(err)
		}
	}
	count := func(sql string, args ...any) (n int) {
		t.Helper()
		if err := pool.QueryRow(ctx, sql, args...).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	s := newScanner(0)
	scan(s, true)

	// Two recordings of one book: join them the way an admin would.
	var workID, first, second string
	if err := pool.QueryRow(ctx, `SELECT mf.content_id FROM media_files mf WHERE mf.file_path = $1`, path("Author/Book One/a.mp3")).Scan(&first); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT mf.content_id FROM media_files mf WHERE mf.file_path = $1`, path("Author/Book Two/b.mp3")).Scan(&second); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT work_content_id FROM book_editions WHERE edition_content_id = $1`, first).Scan(&workID); err != nil {
		t.Fatalf("the scan linked no book: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE book_editions SET work_content_id = $1, link_source = 'manual' WHERE edition_content_id = $2`, workID, second); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM media_items w WHERE w.type = 'book' AND w.content_id <> $1
		AND EXISTS (SELECT 1 FROM media_item_libraries l WHERE l.content_id = w.content_id AND l.media_folder_id = $2)`, workID, folder.ID); err != nil {
		t.Fatal(err)
	}
	wantBook := func(when string, inLibrary bool, editions int) {
		t.Helper()
		if n := count(`SELECT count(*) FROM media_items WHERE content_id = $1`, workID); n != 1 {
			t.Fatalf("%s: the book is gone", when)
		}
		if n := count(`SELECT count(*) FROM media_item_libraries WHERE content_id = $1`, workID); (n == 1) != inLibrary {
			t.Fatalf("%s: the book is in %d libraries, want in its library = %v", when, n, inLibrary)
		}
		if n := count(`SELECT count(*) FROM book_editions WHERE work_content_id = $1`, workID); n != editions {
			t.Fatalf("%s: the book has %d editions, want %d", when, n, editions)
		}
	}

	wantBook("after the first scan", true, 2)
	scan(s, true)
	wantBook("after a full scan", true, 2)
	scan(s, false, filepath.Join(root, "Author", "Book One"))
	wantBook("after a scoped scan", true, 2)
	if _, err := catalog.NewOrphanedProvisionalCleaner(pool).Cleanup(ctx, 0); err != nil {
		t.Fatal(err)
	}
	wantBook("after the orphan sweep", true, 2)

	// One edition goes: the book stays, shown from the other.
	if err := os.RemoveAll(path("Author/Book One")); err != nil {
		t.Fatal(err)
	}
	scan(s, true)
	wantBook("after losing one edition", true, 1)
	var title string
	if err := pool.QueryRow(ctx, `SELECT title FROM media_items WHERE content_id = $1`, workID).Scan(&title); err != nil || title != "Book Two" {
		t.Fatalf("book title = %q, %v, want the remaining edition's", title, err)
	}

	// The last edition's files vanish for a moment: the grace holds the edition
	// out of the library, and the book with it. The author folder stays, so the
	// library does not look unmounted.
	parked := filepath.Join(t.TempDir(), "parked")
	if err := os.Rename(path("Author/Book Two"), parked); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path("Author/keep.txt"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	other := path("Author/Another/c.mp3")
	if err := os.MkdirAll(filepath.Dir(other), 0o755); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile("testdata/audiobook_fixtures/multi_file/part1.mp3")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(other, data, 0o600); err != nil {
		t.Fatal(err)
	}
	held := newScanner(time.Hour)
	scan(held, true)
	wantBook("during the grace", false, 1)
	if err := os.Rename(parked, path("Author/Book Two")); err != nil {
		t.Fatal(err)
	}
	scan(held, true)
	wantBook("after the files returned", true, 1)

	// Deleting the library takes its last edition, and the book.
	if err := catalog.NewFolderRepository(pool).Delete(context.WithoutCancel(ctx), folder.ID); err != nil {
		t.Fatal(err)
	}
	if n := count(`SELECT count(*) FROM media_items WHERE content_id = ANY($1)`, []string{workID, first, second}); n != 0 {
		t.Fatalf("%d of the book and its editions outlived their library", n)
	}
}

// The files of an audiobook and an ebook tie them by their ISBN alone. The
// volumes of a series that all carry one ISBN, as box sets do, stay apart.
func TestScannedISBNTiesEditionsOfOneBookDB(t *testing.T) {
	lib := newBookInfoLibrary(t, "books")
	lib.scanner.SetLiteraryWorkLinker(bookworks.NewService(lib.pool))
	const audio, ebook = "Audio/Road/road.mp3", "Text/Journey/journey.epub"
	isbn := `{"isbn":"` + lib.uniqueISBN(1) + `"}`
	lib.audio(audio, `"album":"The Long Road","artist":"Ada Marsh"`)
	lib.write("Audio/Road/metadata.json", isbn)
	lib.epub(ebook, epubInfo("The Long Road: A Journey", "Ada Marsh"))
	lib.write("Text/Journey/metadata.json", isbn)
	var volumes []string
	// Only their positions tell these from each other.
	for i, title := range []string{"Coast", "Coast Harbor", "Coast Harbor Lights"} {
		volumes = append(volumes, "Audio/"+title+"/book.mp3")
		lib.audio(volumes[i], `"album":"`+title+`","artist":"Ben Ford"`)
		lib.write("Audio/"+title+"/metadata.json", fmt.Sprintf(`{"isbn":"%s","series":["Coast #%d"]}`, lib.uniqueISBN(2), i+1))
	}
	if _, err := lib.scanner.ScanFolder(t.Context(), lib.folder); err != nil {
		t.Fatal(err)
	}
	const book = `SELECT be.work_content_id FROM book_editions be WHERE be.edition_content_id = mi.content_id`
	if a, b := lib.value(audio, book), lib.value(ebook, book); a == "" || a != b {
		t.Errorf("audiobook and ebook with one ISBN are in books %q and %q, want one", a, b)
	}
	seen := make(map[string]bool)
	for _, volume := range volumes {
		seen[lib.value(volume, book)] = true
	}
	if len(seen) != len(volumes) || seen[""] {
		t.Errorf("the volumes of a series with one ISBN are in books %v, want one each", seen)
	}
}

// failingLinker fails the link of every scanned book, as a book that another
// server holds too long would.
type failingLinker struct{ LiteraryWorkLinker }

func (failingLinker) EnsureWork(context.Context, string) (string, error) {
	return "", errors.New("link failed")
}

// Later scans skip an unchanged book, so one whose link failed would stay
// without a book for good. A full scan ends by linking those.
func TestFullScanLinksEditionsWhoseLinkFailedDB(t *testing.T) {
	pool := newBookScanTestPool(t)
	folder, _, path := newAudiobookLibraryWithFiles(t, pool, "Author/Book/a.mp3")
	s := NewScanner(NewFileRepository(pool), fakeAudiobookFFprobe(t), nil, 1, false, 0)
	s.SetLiteraryWorkLinker(failingLinker{bookworks.NewService(pool)})
	if _, err := s.scanAudiobookPaths(t.Context(), folder, folder.Paths, true, false, "", ""); err != nil {
		t.Fatal(err)
	}
	var linked bool
	if err := pool.QueryRow(t.Context(), `SELECT EXISTS (SELECT 1 FROM book_editions be JOIN media_files mf ON mf.content_id = be.edition_content_id
		WHERE mf.file_path = $1)`, path("Author/Book/a.mp3")).Scan(&linked); err != nil || !linked {
		t.Fatalf("edition linked = %v, %v after a full scan", linked, err)
	}
}

// A server can stop between the commit of a changed book and its link. Later
// scans skip the file as unchanged, but the commit recorded that the link is due.
func TestFullScanLinksWhatAStoppedServerLeftDB(t *testing.T) {
	lib := newBookInfoLibrary(t, "ebooks")
	works := bookworks.NewService(lib.pool)
	lib.scanner.SetLiteraryWorkLinker(works)
	const ebook = "Road/road.epub"
	const shown = `SELECT w.title FROM book_editions be JOIN media_items w ON w.content_id = be.work_content_id WHERE be.edition_content_id = mi.content_id`
	const pending = `SELECT count(*)::text FROM book_link_retries r WHERE r.edition_content_id = mi.content_id`
	lib.epub(ebook, epubInfo("The Short Road", "Ada Marsh"))
	lib.scan()
	lib.wantValue("linked", ebook, pending, "0")

	lib.scanner.SetLiteraryWorkLinker(nil)
	lib.write("Road/metadata.json", `{"title":"The Long Road"}`)
	lib.scan()
	lib.wantValue("stopped", ebook, shown, "The Short Road")
	lib.scanner.SetLiteraryWorkLinker(works)
	lib.exec(`UPDATE book_link_retries SET next_attempt_at = next_attempt_at - interval '5 minutes' WHERE edition_content_id = $1`, lib.id(ebook))
	lib.scan()
	lib.wantValue("scanned again", ebook, shown, "The Long Road")
	lib.wantValue("scanned again", ebook, pending, "0")
}
