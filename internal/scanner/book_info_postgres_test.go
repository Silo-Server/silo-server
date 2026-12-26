package scanner

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/bookid"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

// bookInfoLibrary is a library of one kind on disk. It scans it and reads its
// books back. It counts the books queued for enrichment.
type bookInfoLibrary struct {
	t        *testing.T
	pool     *pgxpool.Pool
	root     string
	folder   *models.MediaFolder
	scanner  *Scanner
	probes   string
	enriched atomic.Int64
}

func (l *bookInfoLibrary) Enqueue(context.Context, string, int) error {
	l.enriched.Add(1)
	return nil
}
func (l *bookInfoLibrary) ReconcileMissing(context.Context, int, int, int) (reconciled, inspected int, wrapped bool, err error) {
	return 0, 0, false, nil
}

func newBookInfoLibrary(t *testing.T, kind string) *bookInfoLibrary {
	t.Helper()
	pool := newBookScanTestPool(t)
	l := &bookInfoLibrary{t: t, pool: pool, root: t.TempDir(), folder: newBookScanTestFolder(t, pool, kind), probes: filepath.Join(t.TempDir(), "probes")}
	l.folder.Paths = []string{l.root}
	ffprobe := filepath.Join(t.TempDir(), "ffprobe")
	writeFakeTool(t, ffprobe, `#!/bin/sh
for last; do :; done
echo run >> '`+l.probes+`'
tags=$(cat "$last.tags")
cat <<JSON
{"format":{"format_name":"mp3","duration":"60.0","size":"1","bit_rate":"64000","tags":{$tags}},"streams":[{"index":0,"codec_type":"audio","codec_name":"mp3","channels":2}],"chapters":[]}
JSON
`)
	l.scanner = l.newScanner(pool, ffprobe)
	return l
}

func (l *bookInfoLibrary) newScanner(pool *pgxpool.Pool, ffprobe string) *Scanner {
	s := NewScanner(NewFileRepository(pool), ffprobe, nil, 1, false, time.Hour)
	s.SetEbookEnrichmentQueue(l)
	return s
}

func (l *bookInfoLibrary) path(rel string) string { return filepath.Join(l.root, rel) }

func (l *bookInfoLibrary) write(rel, content string) {
	l.t.Helper()
	_ = os.Remove(l.path(rel)) // it may be unreadable
	if err := writeBookFile(l.path(rel), []byte(content)); err != nil {
		l.t.Fatal(err)
	}
	// Older than every book, as a file copied with its times is. Only a
	// changed time or size may give it away, not a newer one.
	old := time.Now().Add(-time.Duration(len(content)) * time.Hour)
	if err := os.Chtimes(l.path(rel), old, old); err != nil {
		l.t.Fatal(err)
	}
}

func (l *bookInfoLibrary) epub(rel, metadata string) {
	l.t.Helper()
	data, err := os.ReadFile(writeTestEPUBWithOPFBytes(l.t, []byte(`<package><metadata>`+metadata+`</metadata></package>`)))
	if err != nil {
		l.t.Fatal(err)
	}
	if err := writeBookFile(l.path(rel), data); err != nil {
		l.t.Fatal(err)
	}
}

func (l *bookInfoLibrary) fb2(rel, title, author string) {
	l.t.Helper()
	l.write(rel, `<FictionBook><description><title-info><author><last-name>`+author+`</last-name></author><book-title>`+title+`</book-title></title-info></description></FictionBook>`)
}

// audio writes an audio file whose tags are the JSON members tags.
func (l *bookInfoLibrary) audio(rel, tags string) {
	l.t.Helper()
	l.write(rel+".tags", tags)
	l.write(rel, "audio of "+rel)
}

func (l *bookInfoLibrary) remove(rel string) {
	l.t.Helper()
	if err := os.Remove(l.path(rel)); err != nil {
		l.t.Fatal(err)
	}
}

func (l *bookInfoLibrary) rename(from, to string) {
	l.t.Helper()
	if err := os.MkdirAll(filepath.Dir(l.path(to)), 0o755); err != nil {
		l.t.Fatal(err)
	}
	if err := os.Rename(l.path(from), l.path(to)); err != nil {
		l.t.Fatal(err)
	}
}

func (l *bookInfoLibrary) chmod(rel string, mode os.FileMode) {
	l.t.Helper()
	if err := os.Chmod(l.path(rel), mode); err != nil {
		l.t.Fatal(err)
	}
}

func (l *bookInfoLibrary) scan() {
	l.t.Helper()
	if err := l.scanWith(l.scanner); err != nil {
		l.t.Fatal(err)
	}
}

func (l *bookInfoLibrary) scanWith(s *Scanner) error {
	var err error
	switch l.folder.Type {
	case "audiobooks":
		_, err = s.ScanAudiobookFolder(l.t.Context(), l.folder, true)
	case "manga":
		_, err = s.ScanMangaFolder(l.t.Context(), l.folder)
	default:
		_, err = s.ScanEbookFolder(l.t.Context(), l.folder)
	}
	return err
}

func (l *bookInfoLibrary) scanFile(rel string) {
	l.t.Helper()
	if err := l.scanner.ScanFile(l.t.Context(), l.path(rel), l.folder); err != nil {
		l.t.Fatal(err)
	}
}

func (l *bookInfoLibrary) exec(sql string, args ...any) {
	l.t.Helper()
	if _, err := l.pool.Exec(l.t.Context(), sql, args...); err != nil {
		l.t.Fatal(err)
	}
}

// forget makes the library's books look like ones an earlier build indexed.
func (l *bookInfoLibrary) forget() {
	l.t.Helper()
	l.exec(`WITH forgotten AS (DELETE FROM book_info_files WHERE media_folder_id = $1 RETURNING content_id)
		DELETE FROM media_item_work_ids WHERE source = 'file' AND content_id IN (SELECT content_id FROM forgotten)`, l.folder.ID)
}

// value reads one text value of the book at rel; sql may use mi and mf.
func (l *bookInfoLibrary) value(rel, sql string) string {
	l.t.Helper()
	var got string
	if err := l.pool.QueryRow(l.t.Context(), `SELECT COALESCE((`+sql+`)::text, '')
		FROM media_files mf JOIN media_items mi ON mi.content_id = mf.content_id
		WHERE mf.media_folder_id = $1 AND mf.file_path = $2 AND mf.missing_since IS NULL`, l.folder.ID, l.path(rel)).Scan(&got); err != nil {
		l.t.Fatalf("read %s: %v", rel, err)
	}
	return got
}

func (l *bookInfoLibrary) id(rel string) string { l.t.Helper(); return l.value(rel, "mi.content_id") }

const providerIDValue = `SELECT provider_id FROM media_item_provider_ids p WHERE p.content_id = mi.content_id AND p.provider = `

// want checks "title / authors / overview / file work ids" of the book at rel.
func (l *bookInfoLibrary) want(step, rel, want string) {
	l.t.Helper()
	l.wantValue(step, rel, `concat_ws(' / ', mi.title,
		(SELECT string_agg(p.name, ', ' ORDER BY ip.sort_order) FROM item_people ip JOIN people p ON p.id = ip.person_id
		 WHERE ip.content_id = mi.content_id AND ip.kind = 7),
		NULLIF(mi.overview, ''),
		(SELECT string_agg(w.provider_id, ', ' ORDER BY w.provider) FROM media_item_work_ids w
		 WHERE w.content_id = mi.content_id AND w.source = 'file' AND w.evidence = 'file'))`, want)
}

func (l *bookInfoLibrary) wantValue(step, rel, sql, want string) {
	l.t.Helper()
	if got := l.value(rel, sql); got != want {
		l.t.Errorf("%s: %s = %q, want %q", step, rel, got, want)
	}
}

// uniqueISBN is a valid ISBN-13 no other test library uses.
func (l *bookInfoLibrary) uniqueISBN(n int) string {
	for digit := range 10 {
		if isbn, ok := bookid.CanonicalISBN(fmt.Sprintf("979%d%08d%d", n, l.folder.ID, digit)); ok {
			return isbn
		}
	}
	return ""
}

func opfInfo(title, author, description, workID string) string {
	return fmt.Sprintf(`<package xmlns:opf="http://www.idpf.org/2007/opf"><metadata><title>%s</title><creator>%s</creator>
<description>%s</description><identifier opf:scheme="OPENLIBRARY">%s</identifier></metadata></package>`, title, author, description, workID)
}

func epubInfo(title, author string) string {
	return `<title>` + title + `</title><creator>` + author + `</creator><description>Tagged overview</description>`
}

func requireFileModes(t *testing.T) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root can read files of any mode")
	}
}

func TestEbookInfoFilesDB(t *testing.T) {
	lib := newBookInfoLibrary(t, "ebooks")
	const dir = "Author/Emma {hardcover-7}/"
	const book, one, two = dir + "emma.epub", "Shelf/one.epub", "Shelf/two.epub"
	lib.epub(book, epubInfo("Tagged Emma", "Tagged Author"))
	lib.epub(one, epubInfo("Tagged One", "Tagged Author"))
	lib.epub(two, epubInfo("Tagged Two", "Unknown"))
	// A shelf of loose books: metadata.opf is about none of them, one.opf only
	// about one.epub.
	lib.write("Shelf/metadata.opf", opfInfo("Wrong Book", "Wrong Author", "Wrong", "OL9W"))
	lib.write("Shelf/one.opf", opfInfo("Info One", "Info Author", "", ""))
	// A broken file is no reason to lose the book.
	lib.write(dir+"emma.opf", "<package><metadata><title>Broken")
	lib.scan()
	lib.want("broken info file", book, "Tagged Emma / Tagged Author / Tagged overview / 7")
	lib.want("own info file", one, "Info One / Info Author / Tagged overview")
	lib.want("shelf, no author but Calibre's placeholder", two, "Tagged Two / Tagged overview")

	lib.write(dir+"metadata.opf", opfInfo("Info Emma", "Jane Austen", "Info overview", "OL1W"))
	lib.scan()
	lib.want("info file added", book, "Info Emma / Jane Austen / Info overview / 7, OL1W")

	// A second book in the folder: neither its info file nor its tag can be
	// told to be about either one.
	lib.epub(dir+"persuasion.epub", epubInfo("Tagged Persuasion", "Tagged Author"))
	lib.scan()
	lib.want("no longer alone", book, "Tagged Emma / Tagged Author / Tagged overview")
	lib.remove(dir + "persuasion.epub")
	lib.scan()
	lib.want("alone again", book, "Info Emma / Jane Austen / Info overview / 7, OL1W")
	lib.remove(dir + "metadata.opf")
	lib.scan()
	lib.want("info file removed", book, "Tagged Emma / Tagged Author / Tagged overview / 7")

	lib.remove(dir + "emma.opf") // the broken one would hold the book back after an upgrade

	// An earlier build took Calibre's placeholders for a title and an author.
	lib.epub("Placeholder/one.epub", `<title>Tagged Three</title>`)
	lib.write("Placeholder/one.opf", `<package><metadata><title>Unknown</title><creator>Unknown</creator></metadata></package>`)
	lib.scan()
	unknown, err := lib.scanner.resolveBookPeople(t.Context(), []audiobookCredit{{Name: "Unknown", Kind: models.PersonKindAuthor}})
	if err != nil {
		t.Fatal(err)
	}
	if err := lib.scanner.itemRepo.ReplacePeople(t.Context(), lib.id("Placeholder/one.epub"), unknown); err != nil {
		t.Fatal(err)
	}
	lib.exec(`UPDATE media_items SET title = 'Unknown' WHERE content_id = $1`, lib.id("Placeholder/one.epub"))
	lib.forget()
	lib.scan()
	lib.want("placeholder from before the upgrade", "Placeholder/one.epub", "Tagged Three")

	// Values PostgreSQL cannot store: the next source supplies the title.
	long, creators := "", ""
	for i := range 125 {
		long += fmt.Sprintf("%x", sha256.Sum256([]byte{byte(i)}))
	}
	for i := range 20 {
		creators += `<creator>` + long[i*190:(i+1)*190] + `</creator>`
	}
	lib.write(dir+"metadata.json", `{"title":"`+long+`","publishedYear":"0000","description":"JSON overview"}`)
	// Twenty long names make a group key no index takes.
	lib.epub("Long/long.epub", epubInfo("Long", "Tagged Author"))
	lib.write("Long/long.opf", `<package><metadata>`+creators+`</metadata></package>`)
	lib.scan()
	lib.want("unstorable values", book, "Tagged Emma / Tagged Author / JSON overview / 7")
	lib.wantValue("long group key", "Long/long.epub", `SELECT count(*) FROM item_people ip WHERE ip.content_id = mi.content_id`, "20")
}

// The ISBN of an unmatched ebook is one that a file it still has gives. A
// matched ebook keeps its match's.
func TestEbookInfoFileISBNDB(t *testing.T) {
	lib := newBookInfoLibrary(t, "ebooks")
	const book, isbn = "Emma/emma.epub", providerIDValue + `'isbn'`
	embedded, fromFile, matched := lib.uniqueISBN(1), lib.uniqueISBN(2), lib.uniqueISBN(3)
	identifier := `<identifier>` + embedded + `</identifier>`
	lib.epub(book, epubInfo("Emma", "Jane Austen")+identifier)
	lib.write("Emma/metadata.json", `{"isbn":"`+fromFile+`"}`)
	lib.scan()
	lib.wantValue("info file", book, isbn, fromFile)
	lib.remove("Emma/metadata.json")
	lib.scan()
	lib.wantValue("info file removed", book, isbn, embedded)
	lib.epub(book, epubInfo("Emma", "Jane Austen"))
	lib.scan()
	lib.wantValue("replaced by a file without one", book, isbn, "")

	lib.fb2("Other/emma.fb2", "Emma", "Jane Austen")
	lib.write("Other/metadata.json", `{"isbn":"`+fromFile+`"}`)
	lib.scan()
	lib.wantValue("given by another format", book, isbn, fromFile)
	lib.remove("Other/emma.fb2")
	lib.scanFile("Other/emma.fb2")
	lib.wantValue("that format deleted", book, isbn, "")

	lib.exec(`WITH matched AS (UPDATE media_items SET status = 'matched' WHERE content_id = $1)
		INSERT INTO media_item_provider_ids (content_id, provider, provider_id, item_type) VALUES ($1, 'isbn', $2, 'ebook')`, lib.id(book), matched)
	lib.write("Emma/metadata.json", `{"isbn":"`+fromFile+`","title":"Other"}`)
	lib.scan()
	lib.wantValue("matched ebook", book, isbn, matched)
}

// An info file nobody can open keeps what it last said, holds nothing else
// back, and costs an unchanged ebook neither a parse nor an enrichment.
func TestEbookUnreadableInfoFileDB(t *testing.T) {
	requireFileModes(t)
	lib := newBookInfoLibrary(t, "ebooks")
	const book = "Emma/emma.epub"
	lib.epub(book, epubInfo("Tagged Emma", "Tagged Author"))
	lib.write("Emma/emma.opf", opfInfo("Info Emma", "Jane Austen", "", ""))
	lib.write("Emma/metadata.opf", opfInfo("Calibre Emma", "", "Calibre overview", "OL1W"))
	lib.scan()
	lib.want("both readable", book, "Info Emma / Jane Austen / Calibre overview / OL1W")

	lib.chmod("Emma/metadata.opf", 0)
	lib.write("Emma/emma.opf", opfInfo("Edited Emma", "Jane Austen", "", ""))
	lib.scan()
	lib.want("other file edited", book, "Edited Emma / Jane Austen / Calibre overview / OL1W")
	lib.write("Emma/metadata.opf", opfInfo("Calibre Emma", "", "Edited overview", "OL2W"))
	lib.chmod("Emma/metadata.opf", 0)
	lib.scan()
	lib.want("edited while unreadable", book, "Edited Emma / Jane Austen / Calibre overview / OL1W")
	enriched := lib.enriched.Load()
	lib.scan()
	if lib.enriched.Load() != enriched {
		t.Errorf("an unreadable info file queued %d enrichments", lib.enriched.Load()-enriched)
	}
	lib.chmod("Emma/metadata.opf", 0o644)
	lib.scan()
	lib.want("readable again", book, "Edited Emma / Jane Austen / Edited overview / OL2W")

	// The first scan after an upgrade has no record of what emma.opf said, so
	// nothing is written until it reads, not even what the other file says.
	lib.forget()
	lib.chmod("Emma/emma.opf", 0)
	lib.write("Emma/metadata.opf", opfInfo("New Calibre Emma", "", "New overview", "OL3W"))
	enriched = lib.enriched.Load()
	lib.scan()
	lib.scan()
	lib.want("unreadable and never recorded", book, "Edited Emma / Jane Austen / Edited overview")
	id := lib.id(book)
	lib.rename("Emma", "Emma {hardcover-1}")
	lib.scan()
	lib.want("and moved", "Emma {hardcover-1}/emma.epub", "Edited Emma / Jane Austen / Edited overview")
	lib.rename("Emma {hardcover-1}", "Emma")
	lib.scanFile("Emma {hardcover-1}/emma.epub")
	lib.write("Emma/emma.opf", `<package><metadata><ti`) // no more usable than before
	lib.scan()
	lib.want("and back from missing", book, "Edited Emma / Jane Austen / Edited overview")
	if lib.id(book) != id {
		t.Error("an ebook that could not be read lost its item on the way")
	}
	if lib.enriched.Load() != enriched {
		t.Errorf("an ebook left as it was queued %d enrichments", lib.enriched.Load()-enriched)
	}
	lib.write("Emma/emma.opf", `<package><metadata/></package>`)
	lib.scan()
	lib.want("readable and empty", book, "New Calibre Emma / Tagged Author / New overview / OL3W")

	// What names a new ebook cannot be read, so it is no format of another book,
	// nor another of it, until the file says what it is.
	unread := func(name string) {
		lib.write(name+"/"+name+".opf", opfInfo(name, "Writer", "", ""))
		lib.chmod(name+"/"+name+".opf", 0)
	}
	lib.epub("One/One.epub", epubInfo("Shared", "Writer"))
	unread("One")
	lib.scan()
	lib.write("One/One.opf", `<package><metadata><ti`) // not usable in another way
	lib.scan()
	lib.fb2("Two/Two.fb2", "Shared", "Writer")
	unread("Two")
	lib.scan()
	lib.fb2("Three/Three.fb2", "Shared", "Writer")
	lib.scan()
	one, two, three := lib.id("One/One.epub"), lib.id("Two/Two.fb2"), lib.id("Three/Three.fb2")
	if one == two || one == three || two == three {
		t.Errorf("ebooks whose info files cannot be read share items: %s, %s, %s", one, two, three)
	}
	lib.write("One/One.opf", opfInfo("One", "Writer", "", ""))
	lib.chmod("Two/Two.opf", 0o644)
	lib.scan()
	lib.want("named again", "One/One.epub", "One / Writer / Tagged overview")
	lib.want("named again", "Two/Two.fb2", "Two / Writer")
}

// While the disk of an ebook is away, a copy joins the item in its place. The original
// is a book of its own when it is back, at its path or moved meanwhile: two identical
// files never share an item.
func TestEbookBackBesideItsCopyDB(t *testing.T) {
	for _, back := range []string{"Disk", "Moved"} {
		t.Run(back, func(t *testing.T) {
			lib := newBookInfoLibrary(t, "ebooks")
			author := fmt.Sprintf("Author %d", lib.folder.ID)
			lib.epub("Disk/Emma.epub", epubInfo("Emma", author))
			lib.fb2("Emma.fb2", "Emma", author)
			lib.scan()
			id := lib.id("Emma.fb2")

			old := time.Now().Add(-24 * time.Hour)
			if err := os.CopyFS(lib.path("Copy"), os.DirFS(lib.path("Disk"))); err != nil {
				t.Fatal(err)
			}
			for _, rel := range []string{"Disk/Emma.epub", "Copy/Emma.epub"} {
				if err := os.Chtimes(lib.path(rel), old, old); err != nil {
					t.Fatal(err)
				}
			}
			lib.scanFile("Disk/Emma.epub")
			away := "../" + filepath.Base(t.TempDir()) + "/Disk"
			lib.rename("Disk", away)
			if err := os.Mkdir(lib.path("Disk"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(lib.path("Disk"), old, old); err != nil {
				t.Fatal(err)
			}
			lib.exec(`UPDATE media_files SET missing_since = now() WHERE file_path = $1`, lib.path("Disk/Emma.epub"))
			lib.scan()
			if got := lib.id("Copy/Emma.epub"); got != id {
				t.Fatalf("the copy is item %s, want %s", got, id)
			}

			lib.remove("Disk")
			lib.rename(away, back)
			lib.scan()
			if original, copied := lib.id(back+"/Emma.epub"), lib.id("Copy/Emma.epub"); original == id || copied != id {
				t.Errorf("the original is item %s and its copy %s, want another item and %s", original, copied, id)
			}
		})
	}
}

// A folder's files stay with the one book they were about when others arrive,
// and never draw another file to it.
func TestEbookFolderInfoStaysWithItsBookDB(t *testing.T) {
	lib := newBookInfoLibrary(t, "ebooks")
	lib.epub("Box/First.epub", `<title>First</title>`)
	lib.write("Box/metadata.opf", `<package><metadata><title>Second</title></metadata></package>`)
	// Same title and author, but the tags name two works.
	lib.epub("A {hardcover-1}/Emma.epub", `<title>Emma</title><creator>Austen</creator>`)
	lib.fb2("B {hardcover-2}/Emma.fb2", "Emma", "Austen")
	// Control: one work, or none named, is one book.
	lib.fb2("C/Emma.fb2", "Persuasion", "Austen")
	lib.epub("D/Emma.epub", `<title>Persuasion</title><creator>Austen</creator>`)
	// Two files whose names differ in case, and an info file for one.
	lib.epub("Case/Book.epub", `<title>Upper</title>`)
	lib.epub("Case/book.epub", `<title>Lower</title>`)
	lib.write("Case/Book.opf", `<package><metadata><title>Info Upper</title></metadata></package>`)
	lib.scan()
	lib.want("first, alone", "Box/First.epub", "Second")
	if lib.id("A {hardcover-1}/Emma.epub") == lib.id("B {hardcover-2}/Emma.fb2") {
		t.Error("two files whose tags name different works share an item")
	}
	if lib.id("C/Emma.fb2") != lib.id("D/Emma.epub") {
		t.Error("two formats of one book have an item each")
	}
	lib.want("info file of the same case", "Case/Book.epub", "Info Upper")
	lib.want("other case", "Case/book.epub", "Lower")

	// A key made from an info file goes with the file, though another one still
	// says the same about the book.
	same := opfInfo("Mansfield Park", "Austen", "", "")
	lib.epub("Key/one.epub", `<title>One</title><creator>Someone</creator>`)
	lib.write("Key/one.opf", same)
	lib.write("Key/metadata.opf", same)
	lib.scan()
	lib.remove("Key/one.opf")
	lib.scan()
	lib.fb2("E/Mansfield Park.fb2", "Mansfield Park", "Austen")
	lib.scan()
	if lib.id("Key/one.epub") == lib.id("E/Mansfield Park.fb2") {
		t.Error("a file joined a book by a key its info file no longer gives")
	}

	lib.write("Box/Third.epub", "not a zip")
	if err := lib.scanner.ScanFile(t.Context(), lib.path("Box/Third.epub"), lib.folder); err == nil {
		t.Error("the scan of a broken file succeeded because its neighbor was read")
	}
	lib.remove("Box/Third.epub")
	lib.write("Box/Second.cbr", "comic")
	lib.scanFile("Box/Second.cbr")
	if lib.id("Box/First.epub") == lib.id("Box/Second.cbr") {
		t.Error("the new file joined the item its neighbor's metadata.opf described")
	}
	lib.want("first, no longer alone", "Box/First.epub", "First")
	lib.scan()
	lib.want("second", "Box/Second.cbr", "Second")
}

// What only one file of an ebook gave goes with that file.
func TestEbookFileLeavesWithItsInfoDB(t *testing.T) {
	requireFileModes(t)
	lib := newBookInfoLibrary(t, "ebooks")
	lib.epub("Emma/emma.epub", `<title>Emma</title><creator>Austen</creator>`)
	lib.fb2("Emma {hardcover-9}/emma.fb2", "Emma", "Austen")
	lib.epub("Old/persuasion.epub", `<title>Persuasion</title><creator>Austen</creator>`)
	lib.write("Old/persuasion.opf", `<package><metadata><description>Info overview</description></metadata></package>`)
	lib.scan()
	lib.want("both formats", "Emma/emma.epub", "Emma / Austen / 9")
	lib.want("info file", "Old/persuasion.epub", "Persuasion / Austen / Info overview")

	lib.remove("Emma {hardcover-9}/emma.fb2")
	lib.scanFile("Emma {hardcover-9}/emma.fb2")
	lib.want("tagged format deleted", "Emma/emma.epub", "Emma / Austen")

	before := lib.id("Old/persuasion.epub")
	lib.rename("Old/persuasion.epub", "New/persuasion.epub")
	lib.remove("Old/persuasion.opf")
	lib.scan()
	if lib.id("New/persuasion.epub") != before {
		t.Fatal("the renamed ebook got a new item")
	}
	lib.want("renamed without its info file", "New/persuasion.epub", "Persuasion / Austen")

	// The same file under a corrected tag is the same book. Another file with
	// the same details that names another work is not.
	lib.rename("New", "New {hardcover-1}")
	lib.scan()
	lib.rename("New {hardcover-1}", "New {hardcover-2}")
	lib.scan()
	if lib.id("New {hardcover-2}/persuasion.epub") != before {
		t.Error("correcting the tag of an ebook's folder gave it a new item")
	}
	lib.want("corrected tag", "New {hardcover-2}/persuasion.epub", "Persuasion / Austen / 2")
	lib.rename("New {hardcover-2}", "New {hardcover-3}")
	if err := os.Chtimes(lib.path("New {hardcover-3}/persuasion.epub"), time.Now(), time.Now().Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	lib.scan()
	if lib.id("New {hardcover-3}/persuasion.epub") == before {
		t.Error("another file, of another work, took over the ebook's item")
	}

	// The old path of one format is scanned before the new one. An edit made in
	// between still stands, since the file says what it said.
	lib.epub("Both/both.epub", `<title>Both</title><creator>Austen</creator>`)
	lib.fb2("Both/both.fb2", "Both", "Austen")
	lib.write("Both/both.opf", `<package><metadata><description>Info overview</description></metadata></package>`)
	lib.scan()
	lib.rename("Both", "Later")
	lib.scanFile("Both/both.epub")
	lib.exec(`UPDATE media_items SET overview = 'My overview' WHERE content_id = (SELECT content_id FROM media_files WHERE file_path = $1)`, lib.path("Both/both.fb2"))
	lib.scan()
	lib.want("edited between two scans", "Later/both.epub", "Both / Austen / My overview")
	lib.rename("Later/both.epub", "both.epub")
	lib.scanFile("Later/both.epub")
	lib.rename("both.epub", "Later/both.epub")
	lib.chmod("Later/both.opf", 0)
	lib.scan()
	lib.want("back at its path", "Later/both.epub", "Both / Austen / My overview")
	if lib.id("Later/both.epub") != lib.id("Later/both.fb2") {
		t.Error("a format that came back to its path left its ebook")
	}

	// Without an author, only the file itself says that it is the same book.
	lib.write("Plain/plain.pdf", "%PDF-1.4 plain")
	lib.scan()
	before = lib.id("Plain/plain.pdf")
	lib.rename("Plain", "Plain {hardcover-5}")
	lib.scan()
	if lib.id("Plain {hardcover-5}/plain.pdf") != before {
		t.Error("tagging the folder of an ebook without an author gave it a new item")
	}

	// A book two libraries share loses what only a deleted library's file named.
	other := newBookInfoLibrary(t, "ebooks")
	other.epub("Northanger.epub", `<title>Northanger Abbey</title><creator>Austen</creator><identifier>openlibrary:OL9W</identifier>`)
	other.scan()
	lib.fb2("Abbey/Northanger.fb2", "Northanger Abbey", "Austen")
	lib.scan()
	shared, gone := other.id("Northanger.epub"), lib.id("Abbey/Northanger.fb2")
	for _, table := range []string{"media_files", "media_item_libraries", "book_info_files"} {
		lib.exec(`UPDATE `+table+` SET content_id = $1 WHERE content_id = $2`, shared, gone)
	}
	lib.scan()
	lib.want("shared", "Abbey/Northanger.fb2", "Northanger Abbey / Austen / OL9W")
	if err := catalog.NewFolderRepository(lib.pool).Delete(t.Context(), other.folder.ID); err != nil {
		t.Fatal(err)
	}
	lib.scan()
	lib.want("other library deleted", "Abbey/Northanger.fb2", "Northanger Abbey / Austen")
}

func TestAudiobookInfoFilesDB(t *testing.T) {
	lib := newBookInfoLibrary(t, "audiobooks")
	const dir = "Jane Austen/Emma {openlibrary-OL5W}/"
	const part1, part2, infoFile = dir + "part1.mp3", dir + "part2.mp3", dir + "metadata.json"
	// Its own narrator, so another run on the same database is not taken for a
	// moved copy of this book.
	narrator := fmt.Sprintf(`"narrator":"Narrator %d","date":"2015"`, lib.folder.ID)
	tagISBN, infoISBN := lib.uniqueISBN(1), lib.uniqueISBN(2)
	taken, wrong := fmt.Sprintf("T%09d", lib.folder.ID), fmt.Sprintf("W%09d", lib.folder.ID)
	tags := `"album":"Tagged Emma","artist":"Tagged Author","isbn":"` + tagISBN + `","description":"Tagged overview",` + narrator
	lib.audio(part1, tags)
	lib.audio(part2, tags)
	lib.audio("loose one.mp3", `"title":"Loose","artist":"Tagged Author","asin":"`+taken+`"`)
	lib.write("metadata.json", `{"title":"Wrong Book","authors":["Wrong Author"]}`)
	lib.write(infoFile, `{"title":"Info Emma",`)
	probed := func() int {
		data, _ := os.ReadFile(lib.probes)
		return strings.Count(string(data), "run")
	}
	const isbn = `SELECT b.isbn FROM book_info_files b WHERE b.media_folder_id = mf.media_folder_id AND b.root_path = mf.observed_root_path`

	lib.scan()
	lib.want("broken info file", part1, "Tagged Emma / Tagged Author / Tagged overview / OL5W")
	lib.want("library root", "loose one.mp3", "Loose / Tagged Author")
	lib.wantValue("tagged ISBN", part1, isbn, tagISBN)
	lib.wantValue("tagged ISBN is no provider identity", part1, providerIDValue+`'isbn'`, "")

	// Only the info file changes from here on, so no audio is probed again.
	runs := probed()
	lib.write(infoFile, `{"title":"Info Emma","authors":["Jane Austen","Ed Poe"],"description":"Info overview","publisher":"","isbn":"`+infoISBN+`","asin":"`+wrong+`"}`)
	lib.scan()
	lib.want("info file", part1, "Info Emma / Jane Austen, Ed Poe / Info overview / OL5W")
	lib.want("info file, second part", part2, "Info Emma / Jane Austen, Ed Poe / Info overview / OL5W")
	lib.wantValue("info file ISBN", part1, isbn, infoISBN)
	lib.wantValue("info file ASIN", part1, providerIDValue+`'asin'`, wrong)
	lib.write(infoFile, `{"title":"Info Emma","asin":"`+taken+`"}`)
	lib.scan()
	lib.wantValue("ASIN corrected to another book's", part1, providerIDValue+`'asin'`, "")
	lib.remove(infoFile)
	lib.scan()
	lib.want("info file removed", part1, "Tagged Emma / Tagged Author / Tagged overview / OL5W")
	if got := probed(); got != runs {
		t.Errorf("info file changes probed the audio %d times", got-runs)
	}

	// Taking the tag out of the folder name keeps the book and drops the id,
	// although the old path is still indexed when the new one is read.
	before := lib.id(part1)
	lib.rename(dir, "Jane Austen/Emma")
	lib.scan()
	if after := lib.id("Jane Austen/Emma/part1.mp3"); after != before {
		t.Fatalf("renamed folder became item %s, want %s", after, before)
	}
	lib.want("tag removed", "Jane Austen/Emma/part1.mp3", "Tagged Emma / Tagged Author / Tagged overview")

	// The same files under a corrected tag are the same book. Other files with
	// the same details that name another work are not.
	asin1, asin2 := fmt.Sprintf("P%09d", lib.folder.ID), fmt.Sprintf("Q%09d", lib.folder.ID)
	from, to := "Persuasion {openlibrary-OL7W} ["+asin1+"]", "Persuasion {openlibrary-OL8W} ["+asin2+"]"
	persuasion := from + "/a.mp3"
	lib.audio(persuasion, `"album":"Persuasion","artist":"Tagged Author",`+narrator)
	lib.scan()
	before = lib.id(persuasion)
	lib.wantValue("ASIN in the folder name", persuasion, providerIDValue+`'asin'`, asin1)
	lib.rename(from, to)
	lib.scan()
	lib.want("corrected tag", to+"/a.mp3", "Persuasion / Tagged Author / OL8W")
	lib.wantValue("corrected ASIN", to+"/a.mp3", providerIDValue+`'asin'`, asin2)
	if after := lib.id(to + "/a.mp3"); after != before {
		t.Error("correcting the tag of an audiobook's folder gave it a new item")
	}
	lib.write(to+"/metadata.json", `{"asin":"`+wrong+`"}`)
	lib.scan()
	lib.wantValue("another ASIN in the info file", to+"/a.mp3", providerIDValue+`'asin'`, wrong)
	lib.remove(to + "/metadata.json")
	lib.scan()
	lib.forget()
	lib.write(to+"/metadata.json", `{"asin":"`+wrong+`"}`)
	lib.scan()
	lib.wantValue("the same after an upgrade", to+"/a.mp3", providerIDValue+`'asin'`, wrong)
	lib.remove(to + "/metadata.json")
	lib.scan()
	lib.forget()
	last := "Persuasion {openlibrary-OL9W} [" + asin1 + "]"
	lib.rename(to, last)
	lib.scan()
	lib.wantValue("ASIN corrected right after an upgrade", last+"/a.mp3", providerIDValue+`'asin'`, asin1)
	if after := lib.id(last + "/a.mp3"); after != before {
		t.Error("correcting the tag a second time gave the audiobook a new item")
	}
	const sanditon = "Sanditon {openlibrary-OL1W}/a.mp3"
	lib.audio(sanditon, `"album":"Sanditon","artist":"Tagged Author",`+narrator)
	lib.scan()
	before = lib.id(sanditon)
	lib.rename("Sanditon {openlibrary-OL1W}", "Sanditon {openlibrary-OL2W}")
	lib.write("Sanditon {openlibrary-OL2W}/a.mp3", "another recording")
	lib.scan()
	if after := lib.id("Sanditon {openlibrary-OL2W}/a.mp3"); after == before {
		t.Error("other files, of another work, took over the audiobook's item")
	}
}

// The same files are the same audiobook wherever they went and whatever is known
// about it, but two copies are two books.
func TestMovedAudiobookKeepsItsItemDB(t *testing.T) {
	lib := newBookInfoLibrary(t, "audiobooks")
	parts := func(dir string, names ...string) {
		for _, name := range names {
			lib.audio(dir+"/"+name, `"album":"Untitled"`) // no author, narrator or year
		}
	}
	wantID := func(step, rel, want string) {
		t.Helper()
		if got := lib.id(rel); got != want {
			t.Errorf("%s: %s is item %s, want %s", step, rel, got, want)
		}
	}
	parts("Bare", "one.mp3", "two.mp3", "three.mp3")
	lib.scan()
	bare := lib.id("Bare/one.mp3")
	lib.rename("Bare", "Bare {openlibrary-OL1W}")
	lib.scan()
	wantID("tag added", "Bare {openlibrary-OL1W}/one.mp3", bare)

	// The rows of the first folder and of a part removed since are still there,
	// and the watcher reports the vanished path before the new one.
	lib.remove("Bare {openlibrary-OL1W}/three.mp3")
	lib.scan()
	lib.rename("Bare {openlibrary-OL1W}", "Bare {openlibrary-OL2W}")
	lib.scanFile("Bare {openlibrary-OL1W}/one.mp3")
	lib.scan()
	wantID("renamed again", "Bare {openlibrary-OL2W}/one.mp3", bare)
	lib.want("renamed again", "Bare {openlibrary-OL2W}/two.mp3", "Untitled / OL2W")

	copied := func(from, to string) {
		t.Helper()
		if err := os.CopyFS(lib.path(to), os.DirFS(lib.path(from))); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"one.mp3", "two.mp3"} {
			info, err := os.Stat(lib.path(from + "/" + name))
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(lib.path(to+"/"+name), info.ModTime(), info.ModTime()); err != nil {
				t.Fatal(err)
			}
		}
	}
	// Where the book was before is no claim on its item, not even while the book
	// moves on.
	copied("Bare {openlibrary-OL2W}", "Bare")
	lib.scan()
	wantID("copied to its first place", "Bare {openlibrary-OL2W}/one.mp3", bare)
	copied("Bare", "Bare {openlibrary-OL1W}")
	lib.rename("Bare {openlibrary-OL2W}", "Bare {openlibrary-OL3W}")
	lib.write("Bare {openlibrary-OL1W}/one.mp3", "another recording")
	lib.scanFile("Bare {openlibrary-OL1W}/one.mp3")
	lib.scan()
	wantID("moved on", "Bare {openlibrary-OL3W}/one.mp3", bare)
	if first, second := lib.id("Bare/one.mp3"), lib.id("Bare {openlibrary-OL1W}/one.mp3"); first == bare || second == bare || first == second {
		t.Errorf("books at the places a book left have items %s and %s; its own is %s", first, second, bare)
	}

	// A folder renamed and copied before the next scan: whichever is indexed
	// first keeps the item, though both looked for it before either had it.
	parts("Late", "one.mp3", "two.mp3")
	lib.scan()
	late := lib.id("Late/one.mp3")
	lib.rename("Late", "First")
	copied("First", "Second")
	key := int64(lib.folder.ID)
	first, second := fmt.Sprintf("book-first-%d", key), fmt.Sprintf("book-second-%d", key)
	bookGate(t, lib.pool, "media_items", first, fmt.Sprintf(`PERFORM pg_advisory_xact_lock_shared(7503, %d)`, key))
	scan := func(app, rel string) chan error {
		s := lib.newScanner(newNamedPool(t, app), lib.scanner.ffprobePath)
		done := make(chan error, 1)
		go func() { done <- s.ScanFile(t.Context(), lib.path(rel), lib.folder) }()
		lib.waitForLock(app)
		return done
	}
	var results []chan error
	if err := pgx.BeginFunc(t.Context(), lib.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(t.Context(), `SELECT pg_advisory_xact_lock(7503, $1)`, key); err != nil {
			return err
		}
		results = append(results, scan(first, "First/one.mp3"), scan(second, "Second/one.mp3"))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, done := range results {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
	wantID("indexed first", "First/one.mp3", late)
	if lib.id("Second/one.mp3") == late {
		t.Error("two copies of a renamed book share its item")
	}
}

// A scan never waits for a second connection while its transaction holds one: with
// all of them held by publishing scans, none would come.
func TestMovedBookNeedsOneConnectionDB(t *testing.T) {
	for _, kind := range []string{"ebooks", "audiobooks"} {
		t.Run(kind, func(t *testing.T) {
			lib := newBookInfoLibrary(t, kind)
			book := "Old/book.epub"
			if kind == "audiobooks" {
				book = "Old/book.mp3"
				lib.audio(book, fmt.Sprintf(`"title":"Book","artist":"Author","narrator":"Narrator %d","date":"2015"`, lib.folder.ID))
			} else {
				lib.epub(book, epubInfo("Book", "Author"))
			}
			lib.scan()
			id := lib.id(book)
			lib.rename("Old", "New")
			book = strings.Replace(book, "Old", "New", 1)
			// Written again, so that only what the book says finds its item.
			if err := os.Chtimes(lib.path(book), time.Now(), time.Now().Add(-time.Hour)); err != nil {
				t.Fatal(err)
			}
			cfg := lib.pool.Config()
			cfg.MaxConns = 1
			pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer pool.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			if err := lib.newScanner(pool, lib.scanner.ffprobePath).ScanFile(ctx, lib.path(book), lib.folder); err != nil {
				t.Fatal(err)
			}
			if got := lib.id(book); got != id {
				t.Errorf("the moved book is item %s, want %s", got, id)
			}
		})
	}
}

// An admin merged two audiobooks and both folders stay. Each is compared with its own
// last read, so nothing is written again and an edit stands, and each can move or
// drop out and come back on its own.
func TestMergedAudiobookFoldersDB(t *testing.T) {
	lib := newBookInfoLibrary(t, "audiobooks")
	for _, dir := range []string{"One", "Two"} {
		lib.audio(dir+"/"+dir+".mp3", `"title":"Book"`)
		lib.write(dir+"/metadata.json", `{"description":"`+dir+`"}`)
	}
	lib.scan()
	id := lib.id("One/One.mp3")
	other := lib.id("Two/Two.mp3")
	for _, table := range []string{"media_files", "media_item_roots", "book_info_files"} {
		lib.exec(`UPDATE `+table+` SET content_id = $1 WHERE content_id = $2`, id, other)
	}
	lib.exec(`DELETE FROM media_items WHERE content_id = $1`, other)
	lib.exec(`DELETE FROM book_info_files WHERE content_id = $1`, id) // merged before the upgrade
	lib.scan()
	lib.exec(`UPDATE media_items SET overview = 'Mine' WHERE content_id = $1`, id)
	written := func() string {
		return lib.value("One/One.mp3", `SELECT string_agg(b.root_path || b.xmin::text, ',' ORDER BY b.root_path) FROM book_info_files b WHERE b.content_id = mi.content_id`)
	}
	before := written()
	lib.scan()
	lib.scan()
	lib.wantValue("scanned again", "One/One.mp3", "mi.overview", "Mine")
	if after := written(); after != before {
		t.Errorf("scans of unchanged folders wrote their reads again: %s, now %s", before, after)
	}

	away := "../" + filepath.Base(t.TempDir()) + "/Two"
	lib.rename("One", "Three")
	lib.rename("Two", away)
	lib.scan()
	lib.rename(away, "Two")
	lib.scan()
	if one, two := lib.id("Three/One.mp3"), lib.id("Two/Two.mp3"); one != id || two != id {
		t.Errorf("after one folder moved and the other was away, their items are %s and %s, want %s", one, two, id)
	}
	lib.wantValue("moved and back", "Three/One.mp3", "mi.overview", "Mine")

	// Folders with the very same files: one that was away is still the item's.
	same := time.Unix(1577836800, 0)
	for _, file := range []string{"Three/One.mp3", "Two/Two.mp3"} {
		if err := os.Chtimes(lib.path(file), same, same); err != nil {
			t.Fatal(err)
		}
	}
	lib.scan()
	lib.rename("Three", away)
	lib.scan()
	lib.rename(away, "Three")
	lib.scan()
	if three, two := lib.id("Three/One.mp3"), lib.id("Two/Two.mp3"); three != id || two != id {
		t.Errorf("after one of two identical folders was away, their items are %s and %s, want %s", three, two, id)
	}
}

// A book under an offline library root has not left it: a copy elsewhere is another
// book, whether it is recognized by its files or by its credits.
func TestAudiobookUnderOfflineRootKeepsItsItemDB(t *testing.T) {
	for _, emptied := range []bool{false, true} {
		t.Run(fmt.Sprintf("empty folder %t", emptied), func(t *testing.T) {
			lib := newBookInfoLibrary(t, "audiobooks")
			away := t.TempDir()
			lib.folder.Paths = append(lib.folder.Paths, away)
			book := "../" + filepath.Base(away) + "/Book"
			lib.audio(book+"/a.mp3", fmt.Sprintf(`"album":"Book","artist":"Author","narrator":"Narrator %d","date":"2015"`, lib.folder.ID))
			lib.write("other.txt", "keeps this root from looking empty")
			lib.scan()
			id := lib.id(book + "/a.mp3")
			if err := os.CopyFS(lib.path("Copy"), os.DirFS(lib.path(book))); err != nil {
				t.Fatal(err)
			}
			info, err := os.Stat(lib.path(book + "/a.mp3"))
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(lib.path("Copy/a.mp3"), info.ModTime(), info.ModTime()); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(away, away+".offline"); err != nil {
				t.Fatal(err)
			}
			if emptied {
				if err := os.Mkdir(away, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			lib.scanFile("Copy/a.mp3")
			lib.exec(`UPDATE media_files SET missing_since = now() WHERE content_id = $1`, id) // as a nested mount that dropped
			lib.audio("Credits/a.mp3", fmt.Sprintf(`"album":"Book","artist":"Author","narrator":"Narrator %d","date":"2015"`, lib.folder.ID))
			lib.scanFile("Credits/a.mp3")
			if emptied {
				if err := os.Remove(away); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Rename(away+".offline", away); err != nil {
				t.Fatal(err)
			}
			lib.scan()
			if got, files, credits := lib.id(book+"/a.mp3"), lib.id("Copy/a.mp3"), lib.id("Credits/a.mp3"); got != id || files == id || credits == id {
				t.Errorf("after the root was back, the book is item %s, want %s, and the others are %s and %s", got, id, files, credits)
			}
		})
	}
}

// An edit an admin made without locking the field survives every read of files
// that say what they said before. A changed value changes its own field only.
func TestBookFilesChangeOnlyWhatTheySayDB(t *testing.T) {
	requireFileModes(t)
	for _, kind := range []string{"ebooks", "audiobooks"} {
		t.Run(kind, func(t *testing.T) {
			lib := newBookInfoLibrary(t, kind)
			book, table := "Book/book.epub", "ebook_series"
			if kind == "audiobooks" {
				book, table = "Book/book.mp3", "audiobook_series"
				lib.audio(book, `"title":"Tagged","artist":"Tagged Author","description":"Tagged overview"`)
			} else {
				lib.epub(book, epubInfo("Tagged", "Tagged Author"))
			}
			// The parts of the book, by the metadata.json field that gives them.
			columns := []struct{ field, sql string }{
				{"title", `mi.title || ' / ' || mi.sort_title`},
				{"description", `mi.overview`},
				{"language", `mi.original_language`},
				{"genres", `array_to_string(mi.genres, ',')`},
				{"publisher", `array_to_string(mi.studios, ',')`},
				{"publishedDate", `mi.year || ' / ' || left(mi.release_date::text, 10)`},
				{"series", `SELECT series_name || ' #' || series_index FROM ` + table + ` s WHERE s.content_id = mi.content_id`},
				{"authors", `SELECT string_agg(p.name, ',' ORDER BY p.name) FROM item_people ip JOIN people p ON p.id = ip.person_id
					WHERE ip.content_id = mi.content_id AND ip.kind = 7`},
			}
			info := map[string]any{"title": "The File", "description": "File overview", "language": "en", "genres": []string{"File Genre"},
				"publisher": "File House", "publishedDate": "2001-02-03", "series": []string{"File Series #1"}, "authors": []string{"File Author"}}
			rewrites := 0
			rewrite := func() {
				data, err := json.Marshal(info)
				if err != nil {
					t.Fatal(err)
				}
				rewrites++ // another size, the same content
				lib.write("Book/metadata.json", string(data)+strings.Repeat(" ", rewrites))
			}
			want := map[string]string{"title": "The File / File, The", "description": "File overview", "language": "en", "genres": "File Genre",
				"publisher": "File House", "publishedDate": "2001 / 2001-02-03", "series": "File Series #1", "authors": "File Author"}
			check := func(step string) {
				t.Helper()
				for _, column := range columns {
					lib.wantValue(step, book, column.sql, want[column.field])
				}
			}
			rewrite()
			lib.scan()
			check("first read")

			id := lib.id(book)
			lib.exec(`UPDATE media_items SET title = 'Mine', sort_title = 'Mine, The', overview = 'My overview', original_language = 'de', genres = '{My Genre}',
				studios = '{My House}', year = 1901, release_date = '1901-02-03' WHERE content_id = $1`, id)
			lib.exec(`UPDATE `+table+` SET series_name = 'My Series', series_index = 7 WHERE content_id = $1`, id)
			people, err := lib.scanner.resolveBookPeople(t.Context(), []audiobookCredit{{Name: "My Author", Kind: models.PersonKindAuthor}})
			if err != nil {
				t.Fatal(err)
			}
			if err := lib.scanner.itemRepo.ReplacePeople(t.Context(), id, people); err != nil {
				t.Fatal(err)
			}
			want = map[string]string{"title": "Mine / Mine, The", "description": "My overview", "language": "de", "genres": "My Genre",
				"publisher": "My House", "publishedDate": "1901 / 1901-02-03", "series": "My Series #7", "authors": "My Author"}
			rewrite()
			lib.scan()
			check("same content written again")
			rewrite()
			lib.chmod("Book/metadata.json", 0)
			lib.scan()
			check("unreadable")
			lib.write("Book/metadata.json", `{"title": "The Fi`)
			lib.scan()
			check("half written")
			lib.rename("Book", "Moved")
			here := book
			book = strings.Replace(book, "Book", "Moved", 1)
			lib.scan()
			check("moved while half written")
			lib.rename("Moved", "Book")
			book = here
			lib.scan()
			check("moved back")

			for _, change := range []struct {
				field string
				value any
				shown string
			}{
				{"title", "A Change", "A Change / Change, A"},
				{"description", "Changed overview", "Changed overview"},
				{"language", "fr", "fr"},
				{"genres", []string{"One", "Two"}, "One,Two"},
				{"publisher", "Changed House", "Changed House"},
				{"publishedDate", "2002-03-04", "2002 / 2002-03-04"},
				{"series", []string{"File Series #2"}, "File Series #2"},
				{"authors", []string{"Changed Author"}, "Changed Author"},
			} {
				info[change.field], want[change.field] = change.value, change.shown
				rewrite()
				lib.scan()
				check(change.field + " changed")
			}

			// Values the file no longer gives: the next source's or none, but
			// what an admin wrote since stays.
			lib.exec(`UPDATE media_items SET genres = '{Mine again}' WHERE content_id = $1`, id)
			for _, field := range []string{"description", "language", "genres", "publisher", "series", "authors"} {
				delete(info, field)
				want[field] = ""
			}
			want["description"], want["genres"], want["authors"] = "Tagged overview", "Mine again", "Tagged Author"
			rewrite()
			lib.scan()
			check("values removed")

			if kind == "audiobooks" {
				ctx := WithAudiobookTagRereadReset(t.Context(), id, func(ctx context.Context, tx pgx.Tx) error {
					_, err := tx.Exec(ctx, `WITH credits AS (DELETE FROM item_people WHERE content_id = $1)
						UPDATE media_items SET overview = '', genres = '{}', year = 0 WHERE content_id = $1`, id)
					return err
				})
				if _, err := lib.scanner.ScanAudiobookFolder(ctx, lib.folder, true); err != nil {
					t.Fatal(err)
				}
				want["genres"] = ""
				check("reset")
			}
		})
	}
}

// bookGate runs body, a PL/pgSQL statement, before each write to table by a
// connection named app.
func bookGate(t *testing.T, pool *pgxpool.Pool, table, app, body string) {
	t.Helper()
	name := fmt.Sprintf("book_gate_%d", time.Now().UnixNano())
	for _, sql := range []string{
		`CREATE FUNCTION ` + name + `() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
			IF current_setting('application_name') = '` + app + `' THEN ` + body + `; END IF; RETURN NULL; END $$`,
		`CREATE TRIGGER ` + name + ` BEFORE INSERT OR UPDATE ON ` + table + ` FOR EACH STATEMENT EXECUTE FUNCTION ` + name + `()`,
	} {
		if _, err := pool.Exec(t.Context(), sql); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DROP FUNCTION IF EXISTS `+name+`() CASCADE`) })
}

func newNamedPool(t *testing.T, app string) *pgxpool.Pool {
	t.Helper()
	cfg, err := pgxpool.ParseConfig(os.Getenv("SILO_TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["application_name"] = app
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// waitForLock returns once a connection named app waits for a lock.
func (l *bookInfoLibrary) waitForLock(app string) {
	l.t.Helper()
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(10 * time.Millisecond) { //nolint:forbidigo // polls PostgreSQL for the scan's wait
		var waiting bool
		if err := l.pool.QueryRow(l.t.Context(), `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE application_name = $1 AND wait_event_type = 'Lock')`,
			app).Scan(&waiting); err != nil {
			l.t.Fatal(err)
		}
		if waiting {
			return
		}
		if time.Now().After(deadline) {
			l.t.Fatalf("%s never waited", app)
		}
	}
}

// A read whose write fails halfway publishes nothing, so the next scan does the
// whole of it.
func TestFailedBookWritePublishesNothingDB(t *testing.T) {
	for _, tc := range []struct{ kind, table string }{
		{"ebooks", "item_people"},
		{"ebooks", "media_item_work_ids"},
		{"audiobooks", "item_people"},
	} {
		t.Run(tc.kind+" "+tc.table, func(t *testing.T) {
			lib := newBookInfoLibrary(t, tc.kind)
			book := "Book/book.epub"
			if tc.kind == "audiobooks" {
				book = "Book/book.mp3"
				lib.audio(book, `"title":"Old","artist":"Old Author"`)
			} else {
				lib.epub(book, `<title>Old</title><creator>Old Author</creator>`)
			}
			lib.scan()
			if tc.kind == "audiobooks" {
				lib.write("Book/book.opf", opfInfo("New", "New Author", "", "OL4W"))
			} else {
				// No info file: nothing but the EPUB says it needs another read.
				lib.epub(book, `<title>New</title><creator>New Author</creator><identifier>openlibrary:OL4W</identifier>`)
			}
			app := fmt.Sprintf("book-fail-%d", lib.folder.ID)
			bookGate(t, lib.pool, tc.table, app, `RAISE EXCEPTION 'write refused'`)
			if err := lib.scanWith(lib.newScanner(newNamedPool(t, app), lib.scanner.ffprobePath)); err == nil {
				t.Error("the scan hid a failed write")
			}
			lib.want("after the failed write", book, "Old / Old Author")
			lib.scan()
			lib.want("next scan", book, "New / New Author / OL4W")

			// A first import that fails leaves nothing for a later one to inherit.
			first := strings.Replace(book, "Book/book", "First/first", 1)
			if tc.kind == "audiobooks" {
				lib.audio(first, `"title":"First","artist":"First Author"`)
			} else {
				lib.epub(first, `<title>First</title><creator>First Author</creator><identifier>openlibrary:OL5W</identifier>`)
			}
			lib.write("First/first.opf", opfInfo("Wrong", "", "Wrong overview", ""))
			failing := lib.newScanner(newNamedPool(t, app), lib.scanner.ffprobePath)
			if err := failing.ScanFile(t.Context(), lib.path(first), lib.folder); err == nil {
				t.Error("the scan hid a failed first import")
			}
			lib.remove("First/first.opf")
			lib.scan()
			want := "First / First Author"
			if tc.kind == "ebooks" {
				want += " / OL5W"
			}
			lib.want("import after a failed one", first, want)
		})
	}
}

// Two servers read one ebook while its info file changes. Whichever writes
// last, the next scan ends with what the file says now, on one item.
func TestOverlappingEbookReadsDB(t *testing.T) {
	for _, tc := range []struct {
		name    string
		indexed bool
	}{{"indexed", true}, {"new", false}} {
		t.Run(tc.name, func(t *testing.T) { overlappingEbookReads(t, tc.indexed) })
	}
}

func overlappingEbookReads(t *testing.T, indexed bool) {
	t.Helper()
	lib := newBookInfoLibrary(t, "ebooks")
	const book = "Book/book.epub"
	isbn := lib.uniqueISBN(1)
	lib.epub(book, epubInfo("Tagged", "Author")+`<identifier>`+isbn+`</identifier>`)
	if indexed {
		lib.scan()
	}

	key := int64(lib.folder.ID)
	older, newer := fmt.Sprintf("book-older-%d", key), fmt.Sprintf("book-newer-%d", key)
	// The older read stops before it writes the item, the newer one after it
	// wrote the item and before it records the info file.
	bookGate(t, lib.pool, "media_items", older, fmt.Sprintf(`PERFORM pg_advisory_xact_lock_shared(7501, %d)`, key))
	bookGate(t, lib.pool, "media_item_libraries", newer, fmt.Sprintf(`PERFORM pg_advisory_xact_lock_shared(7502, %d)`, key))
	hold, err := lib.pool.Acquire(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer hold.Release()
	if _, err := hold.Exec(t.Context(), `SELECT pg_advisory_lock(7501, $1), pg_advisory_lock(7502, $1)`, key); err != nil {
		t.Fatal(err)
	}
	release := func(gate int) {
		if _, err := hold.Exec(context.Background(), `SELECT pg_advisory_unlock($1, $2)`, gate, key); err != nil {
			t.Error(err)
		}
	}
	scan := func(app string) chan error {
		s := lib.newScanner(newNamedPool(t, app), "ffprobe")
		done := make(chan error, 1)
		go func() { done <- lib.scanWith(s) }()
		lib.waitForLock(app)
		return done
	}

	lib.write("Book/metadata.opf", opfInfo("Older", "Author", "", ""))
	first := scan(older)
	lib.write("Book/metadata.opf", opfInfo("The newest", "Author", "", ""))
	second := scan(newer)
	release(7501)
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	release(7502)
	if err := <-second; err != nil {
		t.Fatal(err)
	}
	lib.scan()
	lib.want("after both reads", book, "The newest / Author / Tagged overview")
	lib.wantValue("after both reads", book, providerIDValue+`'isbn'`, isbn)
	lib.wantValue("items made", book, fmt.Sprintf(`SELECT count(*) FROM media_items made WHERE made.type = 'ebook' AND made.title IN ('Older', 'The newest')
		AND made.created_at > now() - interval '1 minute' AND (made.content_id = mi.content_id OR EXISTS (
			SELECT 1 FROM media_item_libraries ml WHERE ml.content_id = made.content_id AND ml.media_folder_id = %d))`, lib.folder.ID), "1")
}

// An admin's edit locks a book's files and then its item. A scan of the book
// takes them in the same order, so it waits for the edit instead of failing it. When
// the edit merged the book into another, the scan writes to that one.
func TestBookScanWaitsForAdminEditDB(t *testing.T) {
	for _, tc := range []struct {
		kind  string
		merge bool
	}{{"ebooks", false}, {"audiobooks", false}, {"ebooks", true}, {"audiobooks", true}} {
		t.Run(fmt.Sprintf("%s merge %t", tc.kind, tc.merge), func(t *testing.T) {
			kind := tc.kind
			lib := newBookInfoLibrary(t, kind)
			book, other := "Book/book.epub", "Other/other.epub"
			if kind == "audiobooks" {
				book, other = "Book/book.mp3", "Other/other.mp3"
				lib.audio(book, `"title":"Tagged","artist":"Author"`)
				lib.audio(other, `"title":"Other","artist":"Author"`)
			} else {
				lib.epub(book, epubInfo("Tagged", "Author"))
				lib.epub(other, epubInfo("Other", "Author"))
			}
			lib.scan()
			lib.write("Book/book.opf", opfInfo("Info", "Author", "", ""))
			app := fmt.Sprintf("book-edit-%d", lib.folder.ID)
			ctx := access.WithMetadataCurationAuthorizer(t.Context(), func(context.Context, []int) error { return nil })
			id, target := lib.id(book), lib.id(other)
			done := make(chan error, 1)
			err := pgx.BeginFunc(ctx, lib.pool, func(tx pgx.Tx) error {
				// PostgreSQL ends the wait that finds a deadlock first: the edit's.
				if _, err := tx.Exec(ctx, `SET LOCAL deadlock_timeout = '50ms'`); err != nil {
					return err
				}
				if err := catalog.LockMetadataCurationFiles(ctx, tx, id); err != nil {
					return err
				}
				s := lib.newScanner(newNamedPool(t, app), lib.scanner.ffprobePath)
				go func() { done <- lib.scanWith(s) }()
				lib.waitForLock(app)
				if !tc.merge {
					return catalog.GuardMetadataCurationItems(ctx, tx, id)
				}
				for _, table := range []string{"media_files", "media_item_roots", "book_info_files"} {
					if _, err := tx.Exec(ctx, `UPDATE `+table+` SET content_id = $2 WHERE content_id = $1`, id, target); err != nil {
						return err
					}
				}
				_, err := tx.Exec(ctx, `DELETE FROM media_items WHERE content_id = $1`, id)
				return err
			})
			if err != nil {
				t.Errorf("the edit failed: %v", err)
			}
			if err := <-done; err != nil {
				t.Errorf("the scan failed: %v", err)
			}
			lib.wantValue("after the edit", book, "mi.title", "Info")
			want := id
			if tc.merge {
				want = target
			}
			if got := lib.id(book); got != want {
				t.Errorf("after the edit the book is item %s, want %s", got, want)
			}
		})
	}
}

// An unchanged audiobook costs the two queries it did before info files.
func TestUnchangedAudiobookSkipQueriesDB(t *testing.T) {
	const books = 40
	pool := newBookScanTestPool(t)
	folder := newBookScanTestFolder(t, pool, "audiobooks")
	folder.Paths = []string{filepath.Dir(seedUnchangedBooks(t, pool, folder, books)[0])}
	s := NewScanner(NewFileRepository(pool), "ffprobe", nil, 1, false, 0)
	counts := &bookQueryCounts{}
	result, err := s.ScanAudiobookFolder(context.WithValue(t.Context(), bookQueryTraceKey{}, counts), folder, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%d unchanged audiobooks: %d queries", result.Unchanged, counts.total)
	if result.Unchanged != books || counts.total > 2*books+30 {
		t.Fatalf("%d of %d audiobooks unchanged with %d queries; want two per book and a fixed cost", result.Unchanged, books, counts.total)
	}
}

// A reading place belongs to the book. When the format it was saved in is deleted, it
// moves to a format the book still has, at the same fraction.
func TestDeletedEbookFormatKeepsReadingPlaceDB(t *testing.T) {
	for _, tc := range []struct {
		name   string
		remove func(lib *bookInfoLibrary)
	}{
		{"trash", func(lib *bookInfoLibrary) {
			// Neither an EPUB in another library nor one that is missing takes the place.
			other := newBookScanTestFolder(lib.t, lib.pool, "ebooks")
			lib.exec(`INSERT INTO media_files (content_id, media_folder_id, file_path, file_size, base_type, container, missing_since)
				VALUES ($1, $2, $3, 1, 'ebook', 'epub', NULL), ($1, $4, $5, 2, 'ebook', 'epub', now())`,
				lib.id("Both.fb2"), other.ID, lib.path("../other library/Both.epub"), lib.folder.ID, lib.path("Missing.epub"))
			lib.remove("Both.epub")
			lib.scan()
			lib.exec(`UPDATE media_files SET missing_since = now() - interval '2 hours' WHERE file_path = $1`, lib.path("Both.epub"))
			if err := lib.scanWith(NewScanner(NewFileRepository(lib.pool), "", nil, 1, true, time.Hour)); err != nil {
				lib.t.Fatal(err)
			}
		}},
		{"another book at its path", func(lib *bookInfoLibrary) {
			lib.epub("Other.epub", epubInfo("Another Book", "Author"))
			lib.scan()
			other := lib.id("Other.epub")
			lib.remove("Both.epub")
			lib.scan()
			lib.rename("Other.epub", "Both.epub")
			lib.scan()
			if got := lib.id("Both.epub"); got != other {
				lib.t.Fatalf("the moved book is item %s, want %s", got, other)
			}
		}},
		{"library deleted", func(lib *bookInfoLibrary) {
			other := newBookScanTestFolder(lib.t, lib.pool, "ebooks")
			lib.exec(`UPDATE media_files SET media_folder_id = $1 WHERE file_path = $2`, other.ID, lib.path("Both.epub"))
			lib.exec(`INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, lib.id("Both.fb2"), other.ID)
			// Two EPUBs would come first, but one is in a library that is about to be
			// deleted, and another deletion, still running, holds the other.
			next := newBookScanTestFolder(lib.t, lib.pool, "ebooks")
			lib.exec(`UPDATE media_folders SET enabled = false WHERE id = ANY($1)`, []int{other.ID, next.ID})
			lib.exec(`INSERT INTO media_files (content_id, media_folder_id, file_path, file_size, base_type, container)
				VALUES ($1, $2, $3, 1, 'ebook', 'epub'), ($1, $4, $5, 2, 'ebook', 'epub')`,
				lib.id("Both.fb2"), lib.folder.ID, lib.path("Going.epub"), next.ID, lib.path("../next library/Both.epub"))
			going, err := lib.pool.Begin(lib.t.Context())
			if err != nil {
				lib.t.Fatal(err)
			}
			defer func() { _ = going.Rollback(context.Background()) }()
			if _, err := going.Exec(lib.t.Context(), `DELETE FROM media_files WHERE file_path = $1`, lib.path("Going.epub")); err != nil {
				lib.t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(lib.t.Context(), 20*time.Second)
			defer cancel()
			if err := catalog.NewFolderRepository(lib.pool).Delete(ctx, other.ID); err != nil {
				lib.t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lib := newBookInfoLibrary(t, "ebooks")
			lib.epub("Both.epub", epubInfo("Both", "Author"))
			lib.fb2("Both.fb2", "Both", "Author")
			lib.scan()
			id, kept := lib.id("Both.fb2"), lib.value("Both.fb2", "mf.id")
			if lib.id("Both.epub") != id {
				t.Fatal("the two formats have an item each")
			}
			var userID int
			if err := lib.pool.QueryRow(t.Context(), `INSERT INTO users (username, role) VALUES ($1, 'user') RETURNING id`,
				fmt.Sprintf("reading-place-%d", lib.folder.ID)).Scan(&userID); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _, _ = lib.pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, userID) })
			savedAt := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
			lib.exec(`INSERT INTO ebook_reader_progress (user_id, profile_id, content_id, file_id, location, progress, updated_at)
				SELECT $1, place.profile, mf.content_id, mf.id, 'epubcfi(/6/4)', place.progress, $3::timestamptz
				FROM media_files mf, (VALUES ('finished', 1), ('halfway', 0.5), ('opened', 0)) place(profile, progress)
				WHERE mf.file_path = $2`, userID, lib.path("Both.epub"), savedAt)

			tc.remove(lib)

			var got string
			if err := lib.pool.QueryRow(t.Context(), `
				SELECT COALESCE(string_agg(format('%s: %s in file %s at %L, time kept %s',
					profile_id, progress, file_id, location, updated_at = $3::timestamptz), E'\n' ORDER BY profile_id), 'no places')
				FROM ebook_reader_progress WHERE user_id = $1 AND content_id = $2`, userID, id, savedAt).Scan(&got); err != nil {
				t.Fatal(err)
			}
			want := fmt.Sprintf("finished: 1 in file %[1]s at '', time kept t\n"+
				"halfway: 0.5 in file %[1]s at 'fraction:0.500000', time kept t\n"+
				"opened: 0 in file %[1]s at '', time kept t", kept)
			if got != want {
				t.Errorf("places after the file was deleted:\n%s\nwant\n%s", got, want)
			}
		})
	}
}

// A new manga chapter whose info file is broken is listed without it, and shows what
// the file says once it is repaired, though the chapter itself did not change. One
// that is listed keeps what the file said when it breaks later.
func TestMangaChapterReadsRepairedInfoFileDB(t *testing.T) {
	lib := newBookInfoLibrary(t, "manga")
	chapter := "Series/Series Ch. 1.epub"
	lib.epub(chapter, epubInfo("Chapter 1", "Author"))
	lib.write("Series/Series Ch. 1.opf", "<package><metadata>")
	lib.scan()
	lib.wantValue("broken", chapter, "mi.title", "Chapter 1")
	lib.write("Series/Series Ch. 1.opf", `<package><metadata><title>From the file</title></metadata></package>`)
	lib.scan()
	lib.wantValue("repaired", chapter, "mi.title", "From the file")
	before := lib.value(chapter, "mf.file_modified_at::text")
	if lib.scan(); before == "" || lib.value(chapter, "mf.file_modified_at::text") != before {
		t.Errorf("the repaired chapter is read at every scan, time %q", before)
	}
	lib.epub(chapter, epubInfo("Chapter 1, new pages", "Author"))
	lib.write("Series/Series Ch. 1.opf", "<package><metadata>")
	lib.scan()
	lib.wantValue("broken later", chapter, "mi.title", "From the file")
	lib.write("Series/Series Ch. 1.opf", `<package><metadata><title>Chapter One</title></metadata></package>`)
	lib.scan()
	lib.wantValue("repaired again", chapter, "mi.title", "Chapter One")
}
