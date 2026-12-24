package scanner

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/bookid"
	"github.com/Silo-Server/silo-server/internal/catalog"
)

// bookInfoLibrary scans a library of one kind and reads its books back.
type bookInfoLibrary struct {
	t    *testing.T
	pool *pgxpool.Pool
	root string
	id   int
	scan func()
}

func (l *bookInfoLibrary) write(rel, content string) {
	l.t.Helper()
	path := filepath.Join(l.root, rel)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		l.t.Fatal(err)
	}
	writeTestFile(l.t, path, content)
	// Older than every book, as a file copied with its times is. Only a
	// changed time or size may give it away, not a newer one.
	old := time.Now().Add(-time.Duration(len(content)) * time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		l.t.Fatal(err)
	}
}

func (l *bookInfoLibrary) remove(rel string) {
	l.t.Helper()
	if err := os.Remove(filepath.Join(l.root, rel)); err != nil {
		l.t.Fatal(err)
	}
}

// want checks "title / authors / overview / file work ids" of the book at rel.
func (l *bookInfoLibrary) want(step, rel, want string) {
	l.t.Helper()
	var got string
	err := l.pool.QueryRow(l.t.Context(), `
		SELECT concat_ws(' / ', mi.title,
			(SELECT string_agg(p.name, ', ' ORDER BY ip.sort_order) FROM item_people ip JOIN people p ON p.id = ip.person_id
			 WHERE ip.content_id = mi.content_id AND ip.kind = 7),
			mi.overview,
			(SELECT string_agg(w.provider_id, ', ' ORDER BY w.provider) FROM media_item_work_ids w
			 WHERE w.content_id = mi.content_id AND w.source = 'file' AND w.evidence = 'file'))
		FROM media_files mf JOIN media_items mi ON mi.content_id = mf.content_id
		WHERE mf.media_folder_id = $1 AND mf.file_path = $2 AND mf.missing_since IS NULL
	`, l.id, filepath.Join(l.root, rel)).Scan(&got)
	if err != nil {
		l.t.Fatalf("%s: read %s: %v", step, rel, err)
	}
	if got != want {
		l.t.Errorf("%s: %s = %q, want %q", step, rel, got, want)
	}
}

func opfInfo(title, author, description, workID string) string {
	return fmt.Sprintf(`<package xmlns:opf="http://www.idpf.org/2007/opf"><metadata><title>%s</title><creator>%s</creator>
<description>%s</description><identifier opf:scheme="OPENLIBRARY">%s</identifier></metadata></package>`, title, author, description, workID)
}

func TestEbookInfoFilesDB(t *testing.T) {
	pool := newBookScanTestPool(t)
	folder := newBookScanTestFolder(t, pool, "ebooks")
	lib := &bookInfoLibrary{t: t, pool: pool, root: t.TempDir(), id: folder.ID}
	folder.Paths = []string{lib.root}
	s := NewScanner(NewFileRepository(pool), "ffprobe", nil, 1, false, 0)
	lib.scan = func() {
		t.Helper()
		if _, err := s.ScanEbookFolder(t.Context(), folder); err != nil {
			t.Fatal(err)
		}
	}
	epub := func(rel, title string) {
		t.Helper()
		src := writeTestEPUBWithOPFBytes(t, []byte(`<package><metadata><title>`+title+`</title><creator>Tagged Author</creator>
<description>Tagged overview</description></metadata></package>`))
		data, err := os.ReadFile(src)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(filepath.Join(lib.root, rel)), 0o755); err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, filepath.Join(lib.root, rel), string(data))
	}

	const book, one, two = "Author/Emma {hardcover-7}/emma.epub", "Shelf/one.epub", "Shelf/two.epub"
	epub(book, "Tagged Emma")
	epub(one, "Tagged One")
	epub(two, "Tagged Two")
	// A shelf of loose books: metadata.opf is about none of them, one.opf only
	// about one.epub.
	lib.write("Shelf/metadata.opf", opfInfo("Wrong Book", "Wrong Author", "Wrong", "OL9W"))
	lib.write("Shelf/one.opf", opfInfo("Info One", "Info Author", "", ""))
	// A broken file is no reason to lose the book.
	lib.write("Author/Emma {hardcover-7}/emma.opf", "<package><metadata><title>Broken")
	lib.scan()
	lib.want("broken info file", book, "Tagged Emma / Tagged Author / Tagged overview / 7")
	lib.want("own info file", one, "Info One / Info Author / Tagged overview")
	lib.want("shelf", two, "Tagged Two / Tagged Author / Tagged overview")

	lib.write("Author/Emma {hardcover-7}/metadata.opf", opfInfo("Info Emma", "Jane Austen", "Info overview", "OL1W"))
	lib.scan()
	lib.want("info file added", book, "Info Emma / Jane Austen / Info overview / 7, OL1W")

	// A second book in the folder: neither its info file nor its tag can be
	// told to be about either one.
	epub("Author/Emma {hardcover-7}/persuasion.epub", "Tagged Persuasion")
	lib.scan()
	lib.want("no longer alone", book, "Tagged Emma / Tagged Author / Tagged overview")
	lib.remove("Author/Emma {hardcover-7}/persuasion.epub")
	lib.scan()
	lib.want("alone again", book, "Info Emma / Jane Austen / Info overview / 7, OL1W")

	// Unreadable is not removed: what the file last said stands.
	if os.Geteuid() != 0 {
		infoFile := filepath.Join(lib.root, "Author/Emma {hardcover-7}/metadata.opf")
		lib.write("Author/Emma {hardcover-7}/metadata.opf", opfInfo("Edited Emma", "Jane Austen", "Edited overview", "OL2W"))
		if err := os.Chmod(infoFile, 0); err != nil {
			t.Fatal(err)
		}
		lib.scan()
		lib.want("unreadable info file", book, "Info Emma / Jane Austen / Info overview / 7, OL1W")
		if err := os.Chmod(infoFile, 0o644); err != nil {
			t.Fatal(err)
		}
		lib.scan()
		lib.want("readable again", book, "Edited Emma / Jane Austen / Edited overview / 7, OL2W")
	}

	lib.remove("Author/Emma {hardcover-7}/metadata.opf")
	lib.scan()
	lib.want("info file removed", book, "Tagged Emma / Tagged Author / Tagged overview / 7")
}

func TestAudiobookInfoFilesDB(t *testing.T) {
	pool := newBookScanTestPool(t)
	const part1, part2 = "Jane Austen/Emma {openlibrary-OL5W}/part1.mp3", "Jane Austen/Emma {openlibrary-OL5W}/part2.mp3"
	const infoFile = "Jane Austen/Emma {openlibrary-OL5W}/metadata.json"
	folder, root, _ := newAudiobookLibraryWithFiles(t, pool, part1, part2, "loose one.mp3", "loose two.mp3")
	lib := &bookInfoLibrary{t: t, pool: pool, root: root, id: folder.ID}
	// Its own ISBN and narrator, so another run on the same database is neither
	// the holder of the ISBN nor taken for a moved copy of this book.
	isbn := ""
	for digit := range 10 {
		if valid, ok := bookid.CanonicalISBN(fmt.Sprintf("978%09d%d", folder.ID, digit)); ok {
			isbn = valid
		}
	}
	probes := filepath.Join(t.TempDir(), "probes")
	ffprobe := filepath.Join(t.TempDir(), "ffprobe")
	writeFakeTool(t, ffprobe, `#!/bin/sh
echo run >> '`+probes+`'
cat <<'JSON'
{"format":{"format_name":"mp3","duration":"60.0","size":"1","bit_rate":"64000","tags":{"album":"Tagged Emma","artist":"Tagged Author","narrator":"Narrator `+fmt.Sprint(folder.ID)+`","date":"2015","isbn":"`+isbn+`","description":"Tagged overview"}},"streams":[{"index":0,"codec_type":"audio","codec_name":"mp3","channels":2}],"chapters":[]}
JSON
`)
	s := NewScanner(NewFileRepository(pool), ffprobe, nil, 1, false, 0)
	lib.scan = func() {
		t.Helper()
		if _, err := s.ScanAudiobookFolder(t.Context(), folder, true); err != nil {
			t.Fatal(err)
		}
	}
	probed := func() int {
		data, _ := os.ReadFile(probes)
		return strings.Count(string(data), "run")
	}

	lib.write("metadata.json", `{"title":"Wrong Book","authors":["Wrong Author"]}`)
	lib.write(infoFile, `{"title":"Info Emma",`)
	lib.scan()
	lib.want("broken info file", part1, "Tagged Emma / Tagged Author / Tagged overview / OL5W")
	lib.want("library root", "loose one.mp3", "Tagged Emma / Tagged Author / Tagged overview")
	var stored string
	var matched bool
	if err := pool.QueryRow(t.Context(), `SELECT b.isbn, `+catalog.AudiobookProviderMatchedWhere("b.content_id")+`
		FROM book_info_files b WHERE b.media_folder_id = $1 AND b.root_path = $2`, folder.ID, filepath.Dir(filepath.Join(root, part1))).Scan(&stored, &matched); err != nil || stored != isbn || matched {
		t.Errorf("an ISBN tag: stored %q, matched %v, error %v; want %q on an unmatched book", stored, matched, err, isbn)
	}

	// Only the info file changes from here on, so no audio is probed again.
	runs := probed()
	lib.write(infoFile, `{"title":"Info Emma","authors":["Jane Austen","Ed Poe"],"description":"Info overview","publisher":""}`)
	lib.scan()
	lib.want("info file", part1, "Info Emma / Jane Austen, Ed Poe / Info overview / OL5W")
	lib.want("info file, second part", part2, "Info Emma / Jane Austen, Ed Poe / Info overview / OL5W")
	lib.remove(infoFile)
	lib.scan()
	lib.want("info file removed", part1, "Tagged Emma / Tagged Author / Tagged overview / OL5W")
	if got := probed(); got != runs {
		t.Errorf("info file changes probed the audio %d times", got-runs)
	}

	// Taking the tag out of the folder name keeps the book and drops the id,
	// although the old path is still indexed when the new one is read.
	bookID := func(rel string) (id string) {
		t.Helper()
		if err := pool.QueryRow(t.Context(), `SELECT content_id FROM media_files WHERE media_folder_id = $1 AND file_path = $2`,
			folder.ID, filepath.Join(root, rel)).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	before := bookID(part1)
	if err := os.Rename(filepath.Join(root, "Jane Austen/Emma {openlibrary-OL5W}"), filepath.Join(root, "Jane Austen/Emma")); err != nil {
		t.Fatal(err)
	}
	lib.scan()
	if after := bookID("Jane Austen/Emma/part1.mp3"); after != before {
		t.Fatalf("renamed folder became item %s, want %s", after, before)
	}
	lib.want("tag removed", "Jane Austen/Emma/part1.mp3", "Tagged Emma / Tagged Author / Tagged overview")
}
