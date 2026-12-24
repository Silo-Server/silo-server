package scanner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

// booksLibrary is a library on disk and in the database that holds both book
// formats, with one scanner.
type booksLibrary struct {
	pool    *pgxpool.Pool
	folder  *models.MediaFolder
	scanner *Scanner
	folders *catalog.FolderRepository
}

func newBooksLibrary(t *testing.T, formats ...string) *booksLibrary {
	t.Helper()
	pool := newScannerTestPool(t)
	folder, _ := newBookCleanupFolder(t, pool, "books")
	l := &booksLibrary{
		pool: pool, folder: folder, folders: catalog.NewFolderRepository(pool),
		scanner: NewScanner(NewFileRepository(pool), fakeAudiobookFFprobe(t), nil, 1, true, time.Hour),
	}
	if len(formats) > 0 {
		l.setFormats(t, formats...)
	}
	return l
}

func (l *booksLibrary) root() string { return l.folder.Paths[0] }

func (l *booksLibrary) write(t *testing.T, root, name string) string {
	t.Helper()
	path := filepath.Join(root, name)
	data := []byte("audio " + name)
	if SupportsEbookFile(path) {
		data = []byte("%PDF-1.4\n" + name)
		if filepath.Ext(path) == ".epub" {
			data = readBookCleanupEPUB(t)
		}
	}
	if err := writeBookFile(path, data); err != nil {
		t.Fatal(err)
	}
	return path
}

// setFormats changes the formats through the repository, as the library
// editor does, and reloads the folder.
func (l *booksLibrary) setFormats(t *testing.T, formats ...string) {
	t.Helper()
	if _, err := l.folders.Update(t.Context(), l.folder.ID, catalog.UpdateFolderInput{BookFormats: &formats}); err != nil {
		t.Fatal(err)
	}
	folder, err := l.folders.GetByID(t.Context(), l.folder.ID)
	if err != nil {
		t.Fatal(err)
	}
	l.folder = folder
}

func (l *booksLibrary) scan(t *testing.T) *ScanResult {
	t.Helper()
	result, err := l.scanner.ScanFolder(t.Context(), l.folder)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

type bookRow struct {
	contentID, itemType string
	missing, member     bool
	addedAt             time.Time
}

// row returns the cataloged file at path; ok is false when there is none.
func (l *booksLibrary) row(t *testing.T, path string) (row bookRow, ok bool) {
	t.Helper()
	err := l.pool.QueryRow(t.Context(), `
		SELECT mf.content_id, mi.type, mf.missing_since IS NOT NULL, mil.content_id IS NOT NULL, COALESCE(mil.first_seen_at, 'epoch')
		FROM media_files mf JOIN media_items mi ON mi.content_id = mf.content_id
		LEFT JOIN media_item_libraries mil ON mil.content_id = mf.content_id AND mil.media_folder_id = mf.media_folder_id
		WHERE mf.media_folder_id = $1 AND mf.file_path = $2`, l.folder.ID, path).
		Scan(&row.contentID, &row.itemType, &row.missing, &row.member, &row.addedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return bookRow{}, false
	}
	if err != nil {
		t.Fatal(err)
	}
	return row, true
}

func (l *booksLibrary) requireListed(t *testing.T, path, itemType string) bookRow {
	t.Helper()
	row, ok := l.row(t, path)
	if !ok || row.itemType != itemType || row.missing || !row.member {
		t.Fatalf("%s: cataloged %v, row %+v; want a listed %s", filepath.Base(path), ok, row, itemType)
	}
	return row
}

func (l *booksLibrary) warningCode(t *testing.T) string {
	t.Helper()
	warning, err := l.folders.GetScanWarning(t.Context(), l.folder.ID)
	if err != nil {
		t.Fatal(err)
	}
	if warning.Code == nil {
		return ""
	}
	return *warning.Code
}

// One library holds both formats in the same folders. Scanning it again finds
// everything unchanged, and reports both formats in one result and one
// progress count.
func TestBooksLibraryScansBothFormatsDB(t *testing.T) {
	l := newBooksLibrary(t)
	audio := l.write(t, l.root(), "Author/Title/part.m4b")
	epub := l.write(t, l.root(), "Author/Title/Title.epub")

	first := l.scan(t)
	audiobook, ebook := l.requireListed(t, audio, "audiobook"), l.requireListed(t, epub, "ebook")
	if audiobook.contentID == ebook.contentID {
		t.Fatal("the audiobook and the ebook of one folder share an item")
	}
	if first.New != 2 || first.Missing != 0 {
		t.Fatalf("first scan %+v, want 2 new files", first)
	}

	var progress []ProgressUpdate
	ctx := WithProgressReporter(t.Context(), func(update ProgressUpdate) { progress = append(progress, update) })
	second, err := l.scanner.ScanFolder(ctx, l.folder)
	if err != nil {
		t.Fatal(err)
	}
	if second.Unchanged != 2 || second.New+second.Updated+second.Missing+second.MembershipsRemoved+second.ItemsDeleted != 0 {
		t.Fatalf("second scan %+v, want 2 unchanged files and nothing else", second)
	}
	l.requireListed(t, audio, "audiobook")
	l.requireListed(t, epub, "ebook")
	for _, update := range progress {
		if update.TotalFiles != 2 {
			t.Fatalf("progress %+v, want a total of both formats from the start", update)
		}
	}
	if last := progress[len(progress)-1]; last.FilesProcessed != 2 || last.Unchanged != 2 {
		t.Fatalf("last progress %+v, want both books processed", last)
	}
}

// The folder of an audiobook and an ebook has one metadata.opf, which describes
// both. The audiobook walk passes it on, and the audiobook's PDF beside them makes
// it no less the ebook's, in a library scan or through an event of any of them.
func TestBooksInOneFolderShareInfoFileDB(t *testing.T) {
	l := newBooksLibrary(t)
	l.write(t, l.root(), "Title/part.m4b")
	epub, booklet := l.write(t, l.root(), "Title/Title.epub"), l.write(t, l.root(), "Title/Booklet.pdf")
	// A second copy of an ebook is a booklet there like any other.
	second := filepath.Join(l.root(), "Title/Map.pdf")
	if err := os.Link(l.write(t, l.root(), "Maps/Map.pdf"), second); err != nil {
		t.Fatal(err)
	}
	info := filepath.Join(l.root(), "Title/metadata.opf")
	said := 0
	check := func(step string, scan func() error) {
		t.Helper()
		if err := scan(); err != nil {
			t.Fatalf("%s: %v", step, err)
		}
		var overview string
		if err := l.pool.QueryRow(t.Context(), `SELECT overview FROM media_items WHERE content_id = $1`, l.requireListed(t, epub, "ebook").contentID).Scan(&overview); err != nil {
			t.Fatal(err)
		}
		if want := fmt.Sprintf("Said %d", said); overview != want {
			t.Errorf("%s: the ebook says %q, want %q", step, overview, want)
		}
	}
	event := func(path string) func() error {
		return func() error { return l.scanner.ScanFile(t.Context(), path, l.folder) }
	}
	library := func() error { _, err := l.scanner.ScanFolder(t.Context(), l.folder); return err }
	for _, first := range []struct {
		name string
		scan func() error
	}{{"library scan", library}, {"event of the ebook", event(epub)}} {
		said++
		if err := writeBookFile(info, fmt.Appendf(nil, `<package><metadata><description>Said %d</description></metadata></package>`, said)); err != nil {
			t.Fatal(err)
		}
		check(first.name, first.scan)
		check("event of the booklet after the "+first.name, event(booklet))
		check("event of the second copy after the "+first.name, event(second))
		check("event of the ebook after the "+first.name, event(epub))
		check("another library scan", library)
	}
	for _, pdf := range []string{booklet, second} {
		if row, ok := l.row(t, pdf); ok {
			t.Errorf("the booklet %s was cataloged: %+v", filepath.Base(pdf), row)
		}
	}
}

// An ebook row from before files recorded their root can match an audiobook's
// folder. The audiobook still gets an item of its own.
func TestBooksInOneFolderKeepTheirOwnItemsDB(t *testing.T) {
	l := newBooksLibrary(t)
	epub := l.write(t, l.root(), "Author/Title/Title.epub")
	l.scan(t)
	if _, err := l.pool.Exec(t.Context(), `UPDATE media_files SET canonical_root_path = '' WHERE media_folder_id = $1`, l.folder.ID); err != nil {
		t.Fatal(err)
	}
	audio := l.write(t, l.root(), "Author/Title/part.m4b")
	l.scan(t)
	if l.requireListed(t, audio, "audiobook").contentID == l.requireListed(t, epub, "ebook").contentID {
		t.Fatal("the audiobook took over the ebook's item")
	}
}

// A format whose last file was deleted is not an emptied library while the
// other format's books are still there: its file is marked missing, with no
// confirmation asked. The other format is untouched.
func TestBooksScanEmptyFormatBesideOtherDB(t *testing.T) {
	for _, tc := range []struct{ gone, kept, keptType string }{
		{"Author/Title/part.m4b", "Author/Other.epub", "ebook"},
		{"Author/Other.epub", "Author/Title/part.m4b", "audiobook"},
	} {
		t.Run(tc.keptType+" kept", func(t *testing.T) {
			l := newBooksLibrary(t)
			gone, kept := l.write(t, l.root(), tc.gone), l.write(t, l.root(), tc.kept)
			l.scan(t)
			if err := os.Remove(gone); err != nil {
				t.Fatal(err)
			}
			result := l.scan(t)
			if row, ok := l.row(t, gone); !ok || !row.missing || row.member {
				t.Fatalf("deleted file: cataloged %v, row %+v; want it missing and unlisted", ok, row)
			}
			l.requireListed(t, kept, tc.keptType)
			if code := l.warningCode(t); result.Missing != 1 || code != "" {
				t.Fatalf("result %+v, warning %q; want 1 missing file and no warning", result, code)
			}
		})
	}
}

// Two roots hold one format each. When one drops out, unreachable or as a bare
// mount point, its books stay although the other format was found.
func TestBooksScanOfflineRootDB(t *testing.T) {
	for _, offline := range []string{"unreachable", "empty"} {
		for _, lost := range []string{"audiobook", "ebook"} {
			t.Run(offline+"/"+lost, func(t *testing.T) {
				l := newBooksLibrary(t)
				ebookRoot := t.TempDir()
				addBookCleanupRoot(t, l.pool, l.folder, ebookRoot)
				paths := map[string]string{
					"audiobook": l.write(t, l.root(), "Title/part.m4b"),
					"ebook":     l.write(t, ebookRoot, "Title.epub"),
				}
				l.scan(t)
				root := map[string]string{"audiobook": l.root(), "ebook": ebookRoot}[lost]
				if err := os.Rename(root, root+".offline"); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.RemoveAll(root + ".offline") })
				if offline == "empty" {
					if err := os.Mkdir(root, 0o755); err != nil {
						t.Fatal(err)
					}
				}
				if result := l.scan(t); result.Missing != 0 {
					t.Fatalf("result %+v, want nothing marked missing", result)
				}
				for itemType, path := range paths {
					l.requireListed(t, path, itemType)
				}
				if l.warningCode(t) == "" {
					t.Fatal("the offline root raised no warning")
				}
			})
		}
	}
}

// An emptied library still needs the administrator's confirmation, once for
// both formats.
func TestBooksScanEmptiedLibraryNeedsConfirmationDB(t *testing.T) {
	l := newBooksLibrary(t)
	audio, epub := l.write(t, l.root(), "Title/part.m4b"), l.write(t, l.root(), "Other.epub")
	l.scan(t)
	for _, path := range []string{filepath.Dir(audio), epub} {
		if err := os.RemoveAll(path); err != nil {
			t.Fatal(err)
		}
	}
	l.scan(t)
	l.requireListed(t, audio, "audiobook")
	l.requireListed(t, epub, "ebook")
	if code := l.warningCode(t); code != "empty_root" {
		t.Fatalf("warning %q, want empty_root", code)
	}
	if _, err := l.pool.Exec(t.Context(), `UPDATE media_folders SET allow_empty_cleanup_once = true WHERE id = $1`, l.folder.ID); err != nil {
		t.Fatal(err)
	}
	if result := l.scan(t); result.Missing != 2 {
		t.Fatalf("confirmed scan %+v, want both files missing", result)
	}
}

// A changed file reaches the pipeline of its extension, whether it is scanned
// alone, through its folder, or after it was deleted.
func TestBooksScopedScansRouteByExtensionDB(t *testing.T) {
	l := newBooksLibrary(t)
	audio, epub := l.write(t, l.root(), "Title/part.m4b"), l.write(t, l.root(), "Title/Title.epub")
	for path, itemType := range map[string]string{audio: "audiobook", epub: "ebook"} {
		if err := l.scanner.ScanFile(t.Context(), path, l.folder); err != nil {
			t.Fatal(err)
		}
		l.requireListed(t, path, itemType)
	}
	if err := l.scanner.ScanFile(t.Context(), l.write(t, l.root(), "Title/cover.jpg"), l.folder); err == nil {
		t.Fatal("a file of neither format was accepted")
	}

	otherAudio, otherEpub := l.write(t, l.root(), "Two/part.m4b"), l.write(t, l.root(), "Two/Two.epub")
	result, err := l.scanner.ScanSubtree(t.Context(), l.folder, filepath.Join(l.root(), "Two"))
	if err != nil || result.New != 2 {
		t.Fatalf("subtree scan %+v, error %v; want 2 new files", result, err)
	}
	l.requireListed(t, otherAudio, "audiobook")
	l.requireListed(t, otherEpub, "ebook")

	// A deleted ebook leaves; the audiobook in its folder stays.
	if err := os.Remove(epub); err != nil {
		t.Fatal(err)
	}
	if err := l.scanner.ScanFile(t.Context(), epub, l.folder); err != nil {
		t.Fatal(err)
	}
	if row, _ := l.row(t, epub); !row.missing || row.member {
		t.Fatalf("deleted ebook %+v, want it missing and unlisted", row)
	}
	l.requireListed(t, audio, "audiobook")

	// A deleted folder takes both of its books, without a partial-scan warning.
	if err := os.RemoveAll(filepath.Join(l.root(), "Two")); err != nil {
		t.Fatal(err)
	}
	if _, err := l.scanner.ScanSubtree(t.Context(), l.folder, filepath.Join(l.root(), "Two")); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{otherAudio, otherEpub} {
		if row, _ := l.row(t, path); !row.missing {
			t.Fatalf("%s in a deleted folder is not marked missing", filepath.Base(path))
		}
	}
	if code := l.warningCode(t); code != "" {
		t.Fatalf("warning %q after a deleted folder, want none", code)
	}
}

// A PDF that came with an audiobook is not an ebook, wherever in the book's
// folder it sits. Everything else is.
func TestBooksCompanionPDFsDB(t *testing.T) {
	files := []string{
		"Single/part.m4b", "Discs/CD1/01.m4b", "Discs/CD2/01.m4b", "Loose.m4b",
	}
	companions := []string{
		"Single/booklet.pdf", "Discs/booklet.pdf", "Discs/CD1/map.pdf", "Single/Bonus/map.PDF", "Loose.pdf",
	}
	editions := []string{
		"Single/Single.epub", "Author/Series guide.pdf", "Author/Volume/Volume.pdf", "Unrelated.pdf", "Single/Notes/essay.pdf",
		// The ignore files leave out the audio beside it, so it has no audiobook.
		"Preview/Preview.pdf",
	}
	for _, formats := range [][]string{{"audiobook", "ebook"}, {"ebook"}} {
		t.Run(fmt.Sprint(formats), func(t *testing.T) {
			l := newBooksLibrary(t, formats...)
			for _, name := range slices.Concat(files, companions, editions, []string{"Author/Volume two/part.m4b", "Preview/Sample.m4b"}) {
				l.write(t, l.root(), name)
			}
			if err := writeBookFile(filepath.Join(l.root(), "Preview/.siloignore"), []byte("*.m4b\n")); err != nil {
				t.Fatal(err)
			}
			l.scan(t)
			for _, name := range editions {
				l.requireListed(t, filepath.Join(l.root(), name), "ebook")
			}
			for _, name := range companions {
				path := filepath.Join(l.root(), name)
				if len(formats) == 1 {
					// A library of ebooks only imports every PDF.
					l.requireListed(t, path, "ebook")
					continue
				}
				// A monitored change of the PDF alone applies the same rule.
				if err := l.scanner.ScanFile(t.Context(), path, l.folder); err != nil {
					t.Fatal(err)
				}
				if row, ok := l.row(t, path); ok {
					t.Fatalf("companion %s was cataloged: %+v", name, row)
				}
			}
			if len(formats) > 1 {
				// So does one that is no companion.
				if _, err := l.pool.Exec(t.Context(), `DELETE FROM media_files WHERE file_path = $1`, filepath.Join(l.root(), "Preview/Preview.pdf")); err != nil {
					t.Fatal(err)
				}
				if err := l.scanner.ScanFile(t.Context(), filepath.Join(l.root(), "Preview/Preview.pdf"), l.folder); err != nil {
					t.Fatal(err)
				}
				l.requireListed(t, filepath.Join(l.root(), "Preview/Preview.pdf"), "ebook")
				return
			}
			// Switching audiobooks on does not take away a PDF someone may be
			// reading.
			l.setFormats(t, "audiobook", "ebook")
			if result := l.scan(t); result.Missing != 0 {
				t.Fatalf("scan after switching audiobooks on: %+v, want nothing missing", result)
			}
			l.requireListed(t, filepath.Join(l.root(), "Single/booklet.pdf"), "ebook")
		})
	}
}

// A PDF beside audio that cannot be read now is left undecided: nothing is
// cataloged and nothing fails. Once the audio is back the PDF is its booklet, and
// when there turns out to be none it is an ebook.
func TestBooksPDFBesideUnreadAudioDB(t *testing.T) {
	for _, tc := range []struct{ name, unread, audio, pdf string }{
		{"an audio file", "Title/part.m4b", "Title/part.m4b", "Title/map.pdf"},
		{"a disc folder", "Title/CD1", "Title/CD1/part.m4b", "Title/map.pdf"},
		{"the disc folder of an extras folder's book", "Title/CD1", "Title/CD1/part.m4b", "Title/Bonus/map.pdf"},
		{"a loose audio file", "Title.m4b", "Title.m4b", "Title.pdf"},
	} {
		for _, back := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, back %v", tc.name, back), func(t *testing.T) {
				l := newBooksLibrary(t)
				l.write(t, l.root(), "Other/part.m4b")
				loose := l.write(t, l.root(), "Unrelated.pdf")
				pdf, unread := l.write(t, l.root(), tc.pdf), filepath.Join(l.root(), tc.unread)
				if err := os.Symlink(filepath.Join(t.TempDir(), "offline"), unread); err != nil {
					t.Fatal(err)
				}
				if err := l.scanner.ScanFile(t.Context(), pdf, l.folder); err != nil {
					t.Fatalf("event of the PDF: %v", err)
				}
				l.scan(t)
				if row, ok := l.row(t, pdf); ok || l.warningCode(t) != "partial_walk" {
					t.Fatalf("cataloged %v, row %+v, warning %q; want the PDF undecided and a partial walk", ok, row, l.warningCode(t))
				}
				l.requireListed(t, loose, "ebook")
				if err := os.Remove(unread); err != nil {
					t.Fatal(err)
				}
				if back {
					l.write(t, l.root(), tc.audio)
				}
				l.scan(t)
				if !back {
					l.requireListed(t, pdf, "ebook")
				} else if row, ok := l.row(t, pdf); ok {
					t.Fatalf("the booklet was cataloged: %+v", row)
				}
			})
		}
	}
	t.Run("in a folder above", func(t *testing.T) {
		l := newBooksLibrary(t)
		cataloged := l.write(t, l.root(), "Author/Title/Title.pdf")
		l.scan(t)
		l.write(t, l.root(), "Author/Title/part.m4b")
		pdf := l.write(t, l.root(), "Author/Title/map.pdf")
		if err := os.Symlink(filepath.Join(t.TempDir(), "offline"), filepath.Join(l.root(), "Author/Series")); err != nil {
			t.Fatal(err)
		}
		l.scan(t)
		if row, ok := l.row(t, pdf); ok {
			t.Fatalf("the booklet was cataloged: %+v", row)
		}
		l.requireListed(t, cataloged, "ebook")
	})
}

// reader is a profile with reading progress, settings and a highlight in one
// ebook of the library.
type bookReader struct {
	heldEbookCase
	contentID string
	fileID    int
}

func (l *booksLibrary) reader(t *testing.T, epub string) bookReader {
	t.Helper()
	r := bookReader{heldEbookCase: heldEbookCase{pool: l.pool, folder: l.folder, scanner: l.scanner, book: epub}}
	if err := l.pool.QueryRow(t.Context(), `INSERT INTO users (username, role) VALUES ($1, 'user') RETURNING id`,
		fmt.Sprintf("book-reader-%d", l.folder.ID)).Scan(&r.userID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = l.pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, r.userID) })
	r.contentID, r.fileID = r.seedReaderState(t)
	return r
}

// requireKept checks that the ebook is still the reader's, now at path.
func (l *booksLibrary) requireKept(t *testing.T, r bookReader, path string) {
	t.Helper()
	if row := l.requireListed(t, path, "ebook"); row.contentID != r.contentID {
		t.Fatalf("%s is item %s, want the reader's %s", filepath.Base(path), row.contentID, r.contentID)
	}
	if rows := r.readerStateRows(t, r.contentID, r.fileID); rows != 3 {
		t.Fatalf("%d of the reader's 3 progress, settings and highlight rows are left", rows)
	}
}

// noGrace makes the library's scans delete what they find missing at once.
func (l *booksLibrary) noGrace() {
	l.scanner.fileRemovalGrace = 0
	l.scanner.libraryRepo = catalog.NewLibraryItemRepository(l.pool).WithRemovalGrace(0)
}

// Another scan adds an EPUB after this scan's audiobook walk listed the folder.
// The ebook walk reuses that listing, so it does not see the file, and must not
// take it for a deleted one.
func TestBooksScanKeepsEbookAddedBetweenWalksDB(t *testing.T) {
	ctx := t.Context()
	l := newBooksLibrary(t)
	l.noGrace()
	l.write(t, l.root(), "Title/part.m4b")
	l.write(t, l.root(), "Other.epub")
	walkCtx := context.WithValue(ctx, walkListingsKey{}, newBookWalkListings())
	audiobooks, err := l.scanner.walkAudiobooks(walkCtx, l.folder, l.folder.Paths, true, true, "")
	if err != nil {
		t.Fatal(err)
	}
	epub := l.write(t, l.root(), "Title/Title.epub")
	if err := l.scanner.ScanFile(ctx, epub, l.folder); err != nil {
		t.Fatal(err)
	}
	reader := l.reader(t, epub)
	ebooks, err := l.scanner.walkEbooks(walkCtx, l.folder, l.folder.Paths, true, audiobooks)
	if err != nil {
		t.Fatal(err)
	}
	result, err := l.scanner.finishBooks(walkCtx, l.folder, audiobooks, ebooks, true)
	if err != nil || result.Missing != 0 {
		t.Fatalf("scan %+v, error %v; want nothing missing", result, err)
	}
	l.requireKept(t, reader, epub)
}

// A cataloged ebook moves, and is found again by its size and modification time
// whatever its name says. The audiobook PDFs beside it stay out of the catalog,
// scan after scan, also when they have its size and name.
func TestBooksScanFollowsMovedEbookDB(t *testing.T) {
	const old = "Original/Guide - Ada Writer.pdf"
	for _, tc := range []struct {
		name  string
		old   string
		moved string   // where the PDF goes
		other []string // companions of the same size, each with its own time
		copy  []string // companions that are exact copies, their time included
		own   []string // exact copies that are books of their own
		twin  string   // an exact copy the library has too, deleted when the ebook moves
		back  string   // an exact copy the library has too, gone before the ebook moves and back after
		lost  bool     // no file is certainly the PDF
	}{
		{name: "beside audio with a booklet", old: old, moved: "Reissued/Guide - Ada Writer.pdf", other: []string{"Reissued/Extra - Ada Writer.pdf"}},
		{name: "no author in its name", old: "Original/Guide.pdf", moved: "Reissued/Guide.pdf", other: []string{"Reissued/Extra.pdf"}},
		{name: "renamed as well", old: old, moved: "Reissued/Handbook.pdf"},
		{name: "booklet of the same name", old: old, moved: "Essays/Guide - Ada Writer.pdf", other: []string{"Audio/Guide - Ada Writer.pdf"}},
		{name: "copy with an audiobook", old: old, moved: "Essays/Guide - Ada Writer.pdf", copy: []string{"Audio/Guide - Ada Writer.pdf"}},
		{name: "copies with two audiobooks", old: old, moved: "Audio/Guide - Ada Writer.pdf", copy: []string{"Reissued/Booklet.pdf"}},
		{name: "copies of one name", old: old, moved: "Audio/Guide - Ada Writer.pdf", copy: []string{"Reissued/Guide - Ada Writer.pdf"}, lost: true},
		{name: "one of two copies", old: old, moved: "Reissued/Guide - Ada Writer.pdf", twin: "Earlier/Handbook.pdf"},
		{name: "EPUB with a copy", old: "Original/Guide.epub", moved: "Essays/Guide.epub", own: []string{"Shelf/Another.epub"}},
		{name: "EPUB while a copy is back", old: "Original/Guide.epub", moved: "Essays/Guide.epub", back: "Shelf/Guide.epub"},
	} {
		check := func(t *testing.T, event bool) {
			l := newBooksLibrary(t)
			at := func(name string) string { return filepath.Join(l.root(), "Ada Writer", name) }
			l.write(t, l.root(), "Other.epub")
			data := []byte("%PDF-1.4\nguide")
			if filepath.Ext(tc.old) == ".epub" {
				data = readBookCleanupEPUB(t)
			}
			modified := time.Now().Add(-time.Hour).Truncate(time.Second)
			put := func(name string, modified time.Time) {
				t.Helper()
				if err := errors.Join(writeBookFile(at(name), data), os.Chtimes(at(name), modified, modified)); err != nil {
					t.Fatal(err)
				}
			}
			if tc.twin != "" { // cataloged first, so it is the older one
				put(tc.twin, modified)
				l.scan(t)
			}
			if tc.back != "" {
				put(tc.back, modified)
			}
			put(tc.old, modified)
			l.scan(t)
			reader := l.reader(t, at(tc.old))
			if tc.back != "" {
				if err := os.Remove(at(tc.back)); err != nil {
					t.Fatal(err)
				}
				l.scan(t)
				tc.own = []string{tc.back}
			}

			l.write(t, l.root(), "Ada Writer/Audio/part.m4b")
			l.write(t, l.root(), "Ada Writer/Reissued/part.m4b")
			if err := os.MkdirAll(filepath.Dir(at(tc.moved)), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(at(tc.old), at(tc.moved)); err != nil {
				t.Fatal(err)
			}
			if tc.twin != "" {
				if err := os.Remove(at(tc.twin)); err != nil {
					t.Fatal(err)
				}
			}
			for _, name := range tc.other {
				put(name, modified.Add(time.Minute))
			}
			for _, name := range slices.Concat(tc.copy, tc.own) {
				put(name, modified)
			}
			// The booklet's own event can come before anything finds the PDF.
			events := tc.other
			if event {
				events = append(slices.Clone(events), tc.moved)
			}
			for _, name := range events {
				if err := l.scanner.ScanFile(t.Context(), at(name), l.folder); err != nil {
					t.Fatal(err)
				}
			}
			for range 3 {
				result := l.scan(t)
				companions := slices.Concat(tc.other, tc.copy)
				if tc.lost {
					companions = append(companions, tc.moved)
				} else {
					if result.Missing != 0 && tc.twin == "" {
						t.Fatalf("scan %+v, want nothing missing", result)
					}
					l.requireKept(t, reader, at(tc.moved))
				}
				for _, name := range tc.own {
					if l.requireListed(t, at(name), "ebook").contentID == reader.contentID {
						t.Fatalf("the copy %s joined the moved ebook", name)
					}
				}
				for _, name := range companions {
					if row, ok := l.row(t, at(name)); ok {
						t.Fatalf("companion %s was cataloged: %+v", name, row)
					}
				}
			}
		}
		t.Run(tc.name, func(t *testing.T) { check(t, false) })
		if !tc.lost {
			t.Run(tc.name+", by its own event", func(t *testing.T) { check(t, true) })
		}
	}
}

// A library's formats or type change after a scan has walked. What the scan
// found is no longer the library's: it adds nothing, and the files it did not
// find are neither marked missing nor deleted. The scan itself succeeds.
func TestBooksLibraryChangedDuringScanDB(t *testing.T) {
	walk := func(t *testing.T, l *booksLibrary) func() {
		started := l.folder
		audiobooks, err := l.scanner.walkAudiobooks(t.Context(), started, started.Paths, true, true, "")
		if err != nil {
			t.Fatal(err)
		}
		ebooks, err := l.scanner.walkEbooks(t.Context(), started, started.Paths, true, audiobooks)
		if err != nil {
			t.Fatal(err)
		}
		return func() {
			t.Helper()
			if _, err := l.scanner.finishBooks(t.Context(), started, audiobooks, ebooks, true); err != nil {
				t.Fatal(err)
			}
		}
	}
	items := func(t *testing.T, l *booksLibrary) (n int) {
		t.Helper()
		if err := l.pool.QueryRow(t.Context(), `SELECT count(*) FROM media_items`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	for off, on := range map[string]string{"ebook": "audiobook", "audiobook": "ebook"} {
		t.Run(off+" off", func(t *testing.T) {
			l := newBooksLibrary(t)
			l.noGrace()
			paths := map[string]string{"audiobook": l.write(t, l.root(), "Title/part.m4b"), "ebook": l.write(t, l.root(), "Title/Title.epub")}
			l.write(t, l.root(), "Other/part.m4b")
			l.write(t, l.root(), "Other/Other.epub")
			l.scan(t)
			gone := l.requireListed(t, paths[off], off)
			if err := os.Remove(paths[off]); err != nil {
				t.Fatal(err)
			}
			added := map[string]string{"audiobook": l.write(t, l.root(), "New/part.m4b"), "ebook": l.write(t, l.root(), "New/New.epub")}
			started := l.folder
			finish := walk(t, l)
			l.setFormats(t, on)
			before, itemsBefore := l.snapshot(t, gone.contentID), items(t, l)
			finish()
			if err := l.scanner.ScanFile(t.Context(), paths[off], started); err != nil {
				t.Fatalf("scan of the deleted file alone: %v", err)
			}
			// An emptied library root is no reason to keep reporting a hidden file.
			if err := os.Rename(l.root(), l.root()+".away"); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(l.root(), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := l.scanner.ScanFile(t.Context(), paths[off], started); err != nil {
				t.Fatalf("scan of the deleted file in an emptied library: %v", err)
			}
			if err := errors.Join(os.Remove(l.root()), os.Rename(l.root()+".away", l.root())); err != nil {
				t.Fatal(err)
			}
			if after := l.snapshot(t, gone.contentID); after != before {
				t.Fatalf("the hidden book changed from %q to %q", before, after)
			}
			l.requireListed(t, added[on], on)
			if row, ok := l.row(t, added[off]); ok || items(t, l) != itemsBefore+1 {
				t.Fatalf("cataloged %v, row %+v, %d new items; want only the %s added", ok, row, items(t, l)-itemsBefore, on)
			}
		})
	}
	t.Run("audiobooks on", func(t *testing.T) {
		l := newBooksLibrary(t, "ebook")
		moved := l.write(t, l.root(), "Shelf/Guide.pdf")
		l.scan(t)
		reader, guide := l.reader(t, moved), filepath.Join(l.root(), "Title/Guide.pdf")
		l.write(t, l.root(), "Title/part.m4b")
		booklet, epub := l.write(t, l.root(), "Title/Booklet.pdf"), l.write(t, l.root(), "Title/Title.epub")
		if err := os.Rename(moved, guide); err != nil {
			t.Fatal(err)
		}
		started := l.folder
		ebooks, err := l.scanner.walkEbooks(t.Context(), started, started.Paths, true, nil)
		if err != nil {
			t.Fatal(err)
		}
		l.setFormats(t, "audiobook", "ebook")
		if err := l.scanner.finishEbookScan(t.Context(), started, ebooks, true, &ScanResult{}); err != nil {
			t.Fatal(err)
		}
		l.requireListed(t, epub, "ebook")
		l.scan(t)
		l.requireKept(t, reader, guide)
		if row, ok := l.row(t, booklet); ok {
			t.Fatalf("the booklet was cataloged: %+v", row)
		}
	})
	t.Run("made a movie library", func(t *testing.T) {
		l := newBooksLibrary(t)
		l.write(t, l.root(), "Title/part.m4b")
		l.write(t, l.root(), "Title/Title.epub")
		finish, before := walk(t, l), items(t, l)
		for _, kind := range []string{"movies", "books"} {
			if _, err := l.folders.Update(t.Context(), l.folder.ID, catalog.UpdateFolderInput{Type: &kind}); err != nil {
				t.Fatalf("change to %s after the scan: %v", kind, err)
			}
			if kind == "movies" {
				finish()
			}
		}
		if after := items(t, l); after != before {
			t.Fatalf("the scan added %d items to a movie library", after-before)
		}
	})
}

// Switching a format off hides its books everywhere a viewer can look and
// changes nothing else. Scans in between leave them alone. Switching it on
// again brings them back with their added date and progress, without reading a
// file.
func TestBooksFormatOffAndOnDB(t *testing.T) {
	for _, tc := range []struct{ off, on string }{{"ebook", "audiobook"}, {"audiobook", "ebook"}} {
		t.Run(tc.off+" off", func(t *testing.T) {
			ctx := t.Context()
			l := newBooksLibrary(t)
			paths := map[string]string{
				"audiobook": l.write(t, l.root(), "Title/part.m4b"),
				"ebook":     l.write(t, l.root(), "Title/Title.epub"),
			}
			l.scan(t)
			if _, err := l.pool.Exec(ctx, `UPDATE media_item_libraries SET first_seen_at = '2020-01-02' WHERE media_folder_id = $1`, l.folder.ID); err != nil {
				t.Fatal(err)
			}
			hidden := l.requireListed(t, paths[tc.off], tc.off)
			shown := l.requireListed(t, paths[tc.on], tc.on)
			seedBookCleanupProgress(t, l.pool, bookCleanupRow{contentID: hidden.contentID}, bookCleanupRow{})
			before := l.snapshot(t, hidden.contentID)

			l.setFormats(t, tc.on)
			l.requireVisible(t, hidden.contentID, false)
			l.requireVisible(t, shown.contentID, true)

			// The file disappears from the walk's point of view, since its
			// pipeline no longer runs. A trash sweep past the grace, a scoped
			// scan, and the membership repair must all pass it by.
			l.scanner.fileRemovalGrace = 0
			for range 2 {
				if result := l.scan(t); result.Missing+result.FilesDeleted+result.MembershipsRemoved+result.ItemsDeleted != 0 {
					t.Fatalf("scan with %s off: %+v, want no removals", tc.off, result)
				}
			}
			if _, err := l.scanner.ScanSubtree(ctx, l.folder, filepath.Join(l.root(), "Title")); err != nil {
				t.Fatal(err)
			}
			if err := l.scanner.ScanFile(ctx, paths[tc.off], l.folder); err == nil {
				t.Fatal("a file of the switched-off format was scanned")
			}
			// A scan that started before the switch still publishes its books.
			if err := insertEbookLibraryMembership(ctx, l.pool, hidden.contentID, l.folder.ID); err != nil {
				t.Fatal(err)
			}
			l.requireVisible(t, hidden.contentID, false)
			if after := l.snapshot(t, hidden.contentID); after != before {
				t.Fatalf("hidden book changed from %s to %s", before, after)
			}

			// An unreadable file proves that nothing reads it again.
			if err := os.Chmod(paths[tc.off], 0); err != nil {
				t.Fatal(err)
			}
			l.setFormats(t, "audiobook", "ebook")
			l.requireVisible(t, hidden.contentID, true)
			row := l.requireListed(t, paths[tc.off], tc.off)
			if row.contentID != hidden.contentID || !row.addedAt.Equal(hidden.addedAt) {
				t.Fatalf("restored %+v, want item %s added %s", row, hidden.contentID, hidden.addedAt)
			}
			if after := l.snapshot(t, hidden.contentID); after != before {
				t.Fatalf("restored book changed from %s to %s", before, after)
			}
			if result := l.scan(t); result.Unchanged != 2 || result.New+result.Updated+result.Missing != 0 {
				t.Fatalf("scan after switching on: %+v, want both files unchanged", result)
			}
		})
	}
}

// A scan publishes a book while its format is being switched off. The insert
// waits for the switch and then follows it.
func TestBookPublishedDuringFormatSwitchIsHiddenDB(t *testing.T) {
	ctx := t.Context()
	l := newBooksLibrary(t)
	epub := l.write(t, l.root(), "Title.epub")
	l.scan(t)
	book := l.requireListed(t, epub, "ebook").contentID
	if _, err := l.pool.Exec(ctx, `DELETE FROM media_item_libraries WHERE content_id = $1`, book); err != nil {
		t.Fatal(err)
	}

	tx, err := l.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	var switching int
	if err := tx.QueryRow(ctx, `SELECT pg_backend_pid() FROM media_folders WHERE id = $1 FOR UPDATE`, l.folder.ID).Scan(&switching); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `UPDATE media_folders SET book_formats = '{audiobook}' WHERE id = $1`, l.folder.ID); err != nil {
		t.Fatal(err)
	}
	if err := catalog.ApplyBookFormatsTx(ctx, tx, l.folder.ID); err != nil {
		t.Fatal(err)
	}
	published := make(chan error, 1)
	go func() { published <- insertEbookLibraryMembership(ctx, l.pool, book, l.folder.ID) }()
	for waiting := false; !waiting; {
		select {
		case err := <-published:
			t.Fatalf("the insert did not wait for the switch: %v", err)
		default:
		}
		if err := l.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE $1 = ANY (pg_blocking_pids(pid)))`, switching).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-published; err != nil {
		t.Fatal(err)
	}
	l.requireVisible(t, book, false)
}

// snapshot renders what must survive hiding: the item, its files and progress.
func (l *booksLibrary) snapshot(t *testing.T, contentID string) string {
	t.Helper()
	var out string
	if err := l.pool.QueryRow(t.Context(), `
		SELECT concat_ws(' ',
			(SELECT count(*) FROM media_items WHERE content_id = $1),
			(SELECT string_agg(concat(id, ':', missing_since IS NULL, ':', file_size), ',' ORDER BY id) FROM media_files WHERE content_id = $1),
			(SELECT string_agg(concat(profile_id, ':', position_seconds), ',' ORDER BY profile_id) FROM user_watch_progress WHERE media_item_id = $1))`,
		contentID).Scan(&out); err != nil {
		t.Fatal(err)
	}
	return out
}

// requireVisible checks the ways a viewer reaches an item: the library's own
// list, a listing over every library, and by ID, for a viewer limited to the
// library and for one who may see every library.
func (l *booksLibrary) requireVisible(t *testing.T, contentID string, want bool) {
	t.Helper()
	ctx := context.WithoutCancel(t.Context())
	items, libraries := catalog.NewItemRepository(l.pool), catalog.NewLibraryItemRepository(l.pool)
	inFolder, err := libraries.GetItemsInFolder(ctx, []string{contentID}, l.folder.ID)
	if err != nil {
		t.Fatal(err)
	}
	if inFolder[contentID] != want {
		t.Errorf("listed in its library = %v, want %v", inFolder[contentID], want)
	}
	for name, filter := range map[string]catalog.AccessFilter{
		"unrestricted": {}, "limited": {AllowedLibraryIDs: []int{l.folder.ID}},
	} {
		listed, err := items.EnsureListedIDs(ctx, []string{contentID}, filter)
		if err != nil {
			t.Fatal(err)
		}
		byID, err := items.EnsureAccessibleIDs(ctx, []string{contentID}, filter)
		if err != nil {
			t.Fatal(err)
		}
		progress, err := libraries.FilterAccessibleContentIDs(ctx, []string{contentID}, filter.AllowedLibraryIDs, nil, filter.MaturityLimits)
		if err != nil {
			t.Fatal(err)
		}
		item, err := items.GetByID(ctx, contentID)
		if err != nil {
			t.Fatal(err)
		}
		opened := items.EnsureLoadedAccessible(ctx, item, filter) == nil
		if listed[contentID] != want || byID[contentID] != want || progress[contentID] != want || opened != want {
			t.Errorf("%s viewer: listed %v, by ID %v, progress %v, opened %v; want %v",
				name, listed[contentID], byID[contentID], progress[contentID], opened, want)
		}
	}
}
