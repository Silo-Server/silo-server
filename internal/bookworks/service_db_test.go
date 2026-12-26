package bookworks

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/contentid"
)

// shelf is one test's library on the shared test database. Every title,
// author and ID it makes carries a random tag, so tests do not match each
// other's books.
type shelf struct {
	t       *testing.T
	pool    *pgxpool.Pool
	service *Service
	tag     string
	library int
	workNo  int
	added   int
}

func skipWithoutDatabase(t *testing.T) {
	t.Helper()
	if os.Getenv("SILO_TEST_DATABASE_URL") == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
}

func newShelf(t *testing.T) *shelf {
	t.Helper()
	skipWithoutDatabase(t)
	t.Parallel()
	return openShelf(t)
}

func openShelf(t *testing.T) *shelf {
	t.Helper()
	pool, err := pgxpool.New(t.Context(), os.Getenv("SILO_TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	id := uuid.New()
	s := &shelf{t: t, pool: pool, service: NewService(pool), tag: strings.ReplaceAll(id.String(), "-", "")}
	// Catalog work numbers are global, so each test takes a range of its own.
	s.workNo = 1_000_000_000 + int(id.ID())*1000
	s.library = s.addLibrary()
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = pool.Exec(ctx, `DELETE FROM media_items WHERE content_id LIKE $1`, s.tag+"%")
		_, _ = pool.Exec(ctx, `DELETE FROM media_folders WHERE name = $1`, s.tag)
		_, _ = pool.Exec(ctx, `DELETE FROM people WHERE name LIKE $1`, "%"+s.tag+"%")
		_, _ = pool.Exec(ctx, `DELETE FROM users WHERE username = $1`, s.tag)
	})
	return s
}

func (s *shelf) addLibrary() int {
	s.t.Helper()
	var id int
	s.scan(&id, `INSERT INTO media_folders (type, name, enabled) VALUES ('books', $1, true) RETURNING id`, s.tag)
	return id
}

func (s *shelf) exec(sql string, args ...any) {
	s.t.Helper()
	if _, err := s.pool.Exec(context.Background(), sql, args...); err != nil {
		s.t.Fatalf("%s: %v", sql, err)
	}
}

func (s *shelf) scan(dest any, sql string, args ...any) {
	s.t.Helper()
	if err := s.pool.QueryRow(context.Background(), sql, args...).Scan(dest); err != nil {
		s.t.Fatalf("%s: %v", sql, err)
	}
}

func (s *shelf) strings(sql string, args ...any) []string {
	s.t.Helper()
	rows, err := s.pool.Query(context.Background(), sql, args...)
	if err != nil {
		s.t.Fatal(err)
	}
	values, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		s.t.Fatal(err)
	}
	return values
}

type book struct {
	kind, title, author, narrator string
	series                        string
	index                         float64
	path                          string
	ids                           map[string]string
	// fileISBN is what its own files give.
	fileISBN string
	// openLibrary and hardcover are book numbers, and source who named them.
	openLibrary, hardcover int
	source                 string
}

// add stores an edition as a scan leaves it, with its file, and returns its ID.
func (s *shelf) add(b book) string {
	s.t.Helper()
	s.added++
	id := fmt.Sprintf("%s-%02d", s.tag, s.added)
	if b.kind == "" {
		b.kind = kindAudiobook
	}
	// Each edition is older than the next, as if scanned in turn.
	s.exec(`INSERT INTO media_items (content_id, type, title, status, created_at)
		VALUES ($1, $2, $3, '', now() - interval '1 day' + $4 * interval '1 minute')`, id, b.kind, b.title, s.added)
	for kind, name := range map[int]string{7: b.author, 8: b.narrator} {
		if name == "" {
			continue
		}
		// The tag joins the surname, wherever the name puts it.
		if last, first, ok := strings.Cut(name, ", "); ok {
			name = last + s.tag + ", " + first
		} else {
			name += s.tag
		}
		var person int64
		s.scan(&person, `INSERT INTO people (id, name, sort_name) SELECT COALESCE(MAX(id), 0) + 1 + floor(random() * 1e12)::bigint, $1, $1 FROM people RETURNING id`, name)
		s.exec(`INSERT INTO item_people (id, content_id, person_id, kind) VALUES ($1, $2, $1, $3)`, person, id, kind)
	}
	if b.series != "" {
		s.exec(`INSERT INTO `+b.kind+`_series (content_id, series_name, series_index) VALUES ($1, $2, NULLIF($3::numeric, 0))`, id, b.series+" "+s.tag, b.index)
	}
	for provider, value := range b.ids {
		// One item of a type holds an ID, so a second one that carries it is stored
		// without, as the scanner does.
		s.exec(`INSERT INTO media_item_provider_ids (content_id, provider, provider_id, item_type) VALUES ($1, $2, $3, $4)
			ON CONFLICT DO NOTHING`, id, provider, value, b.kind)
	}
	s.claims(id, b)
	if b.path == "" {
		b.path = fmt.Sprintf("%02d/book", s.added)
	}
	path := "/" + s.tag + "/" + b.path
	root := path
	if b.kind == kindAudiobook {
		root = path[:strings.LastIndex(path, "/")]
	}
	s.exec(`INSERT INTO media_files (content_id, media_folder_id, file_path, canonical_root_path, observed_root_path)
		VALUES ($1, $2, $3, $4, $4)`, id, s.library, path, root)
	s.exec(`INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, id, s.library)
	if b.fileISBN != "" {
		s.readISBN(id, path, b.fileISBN)
	}
	return id
}

// readISBN stores the ISBN that a read of the edition's file at path gave.
func (s *shelf) readISBN(id, path, isbn string) {
	s.t.Helper()
	s.exec(`INSERT INTO book_info_files (media_folder_id, root_path, content_id, isbn, updated_at) VALUES ($1, $2, $3, $4, clock_timestamp())`,
		s.library, path, id, isbn)
}

// claims sets the work IDs of an edition to the book's.
func (s *shelf) claims(id string, b book) {
	s.t.Helper()
	s.setClaim(id, "openlibrary_work", b.openLibrary, fmt.Sprintf("OL%dW", s.workNo+b.openLibrary), b.source)
	s.setClaim(id, "hardcover", b.hardcover, fmt.Sprint(s.workNo+b.hardcover), b.source)
}

// setClaim stores one as the scanner and the metadata service do: a row that
// says the same keeps its time.
func (s *shelf) setClaim(id, provider string, number int, value, source string) {
	s.t.Helper()
	if number == 0 {
		s.exec(`DELETE FROM media_item_work_ids WHERE content_id = $1 AND provider = $2`, id, provider)
		return
	}
	s.exec(`INSERT INTO media_item_work_ids (content_id, provider, provider_id, source) VALUES ($1, $2, $3, $4)
		ON CONFLICT (content_id, provider) DO UPDATE SET provider_id = EXCLUDED.provider_id, source = EXCLUDED.source, updated_at = now()
		WHERE (media_item_work_ids.provider_id, media_item_work_ids.source) IS DISTINCT FROM (EXCLUDED.provider_id, EXCLUDED.source)`,
		id, provider, value, source)
}

// worldBook gives a book of a random world this shelf's own names and IDs.
func (s *shelf) worldBook(i int, b worldBook) book {
	out := book{kind: b.kind, title: b.title, author: b.author, series: b.series, index: float64(b.index), openLibrary: b.openLibrary, hardcover: b.hardcover, source: "7"}
	if b.fromFile {
		out.source = claimSourceFile
	}
	if b.isbn != 0 {
		// The scanner copies an ebook's to its provider IDs.
		if out.fileISBN = s.isbn(b.isbn); b.kind == kindEbook {
			out.ids = map[string]string{"isbn": out.fileISBN}
		}
	}
	if b.author == "" {
		// Without an author nothing ties the title to this shelf.
		out.title += " " + s.tag
	}
	out.path = fmt.Sprintf("%s/%d.epub", b.dir, i)
	if b.kind == kindAudiobook {
		out.path = fmt.Sprintf("%s/%d.m4b", b.dir, i)
	}
	return out
}

// claim stores the OpenLibrary work an edition's source names, replacing the
// last one.
func (s *shelf) claim(id string, openLibrary int, source string) {
	s.t.Helper()
	s.setClaim(id, "openlibrary_work", openLibrary, fmt.Sprintf("OL%dW", s.workNo+openLibrary), source)
}

func (s *shelf) favorite(workID string) {
	s.t.Helper()
	var user int
	s.scan(&user, `INSERT INTO users (username, email, password_hash, role) VALUES ($1, $1, '', 'user') RETURNING id`, s.tag)
	s.exec(`INSERT INTO user_favorites (user_id, profile_id, media_item_id) VALUES ($1, $2, $3)`, user, s.tag, workID)
}

func (s *shelf) favorites() []string {
	s.t.Helper()
	return s.strings(`SELECT media_item_id FROM user_favorites WHERE profile_id = $1`, s.tag)
}

// isbn returns the nth valid ISBN-13 of this test's own.
func (s *shelf) isbn(n int) string {
	digits := fmt.Sprintf("978%09d", (s.workNo/1000+n)%1_000_000_000)
	sum := 0
	for i, digit := range digits {
		sum += int(digit-'0') * (1 + i%2*2)
	}
	return fmt.Sprintf("%s%d", digits, (10-sum%10)%10)
}

func (s *shelf) openLibraryID(n int) string {
	id, _ := contentid.ForBook(contentid.ProviderOpenLibrary, fmt.Sprintf("OL%dW", s.workNo+n))
	return id
}

func (s *shelf) ensure(id string) string {
	s.t.Helper()
	workID, err := s.service.EnsureWork(context.Background(), id)
	if err != nil {
		s.t.Fatal(err)
	}
	return workID
}

// workOf returns the work an edition is linked to, "" when it has none.
func (s *shelf) workOf(id string) string {
	s.t.Helper()
	works := s.strings(`SELECT work_content_id FROM book_editions WHERE edition_content_id = $1`, id)
	if len(works) == 0 {
		return ""
	}
	return works[0]
}

// wantGroups fails unless the editions form exactly these books, and no work is
// left over.
func (s *shelf) wantGroups(groups ...[]string) {
	s.t.Helper()
	works := make(map[string]bool)
	for _, group := range groups {
		first := s.workOf(group[0])
		if first == "" || works[first] {
			s.t.Fatalf("edition %s has work %q, want one of its own group", group[0], first)
		}
		works[first] = true
		for _, id := range group[1:] {
			if got := s.workOf(id); got != first {
				s.t.Fatalf("editions %s and %s have works %s and %s, want one", group[0], id, first, got)
			}
		}
	}
	all := s.strings(`SELECT DISTINCT mil.content_id FROM media_item_libraries mil JOIN media_items mi USING (content_id)
		JOIN media_folders f ON f.id = mil.media_folder_id WHERE f.name = $1 AND mi.type = 'book' ORDER BY 1`, s.tag)
	if want := slices.Sorted(maps.Keys(works)); !slices.Equal(all, want) {
		s.t.Fatalf("works in the libraries = %q, want %q", all, want)
	}
}

func (s *shelf) wantTogether(a, b string) {
	s.t.Helper()
	if x, y := s.workOf(a), s.workOf(b); x == "" || x != y {
		s.t.Fatalf("editions %s and %s have works %q and %q, want one", a, b, x, y)
	}
}

func TestEnsureWorkJoinsEditionsOfOneBookDB(t *testing.T) {
	s := newShelf(t)
	// Audio files often carry the ISBN of the print edition, so both recordings
	// and the ebook have one ISBN. Only that ties the three.
	isbn := s.isbn(1)
	first := s.add(book{title: "The Long Road", author: "Ada Marsh", narrator: "Nell Reed", fileISBN: isbn})
	second := s.add(book{title: "The Long Road: A Journey, Illustrated", author: "Marsh, Ada", narrator: "Tom Hale", fileISBN: isbn})
	ebook := s.add(book{kind: kindEbook, title: "Long Road, Illustrated", author: "Ada Marsh", ids: map[string]string{"isbn": isbn}, fileISBN: isbn})
	for _, id := range []string{first, second, ebook} {
		s.ensure(id)
	}
	s.wantGroups([]string{first, second, ebook})

	workID := s.workOf(first)
	if want := contentid.LocalBookIDs(contentid.BookAnchors{Title: "The Long Road", ISBN: isbn})[0]; workID != want {
		t.Fatalf("work = %s, want the ID of its ISBN %s", workID, want)
	}
	var got struct {
		Title, Status, Rating string
		Dated, Unrated        bool
		Narrators, Authors    int
	}
	if err := s.pool.QueryRow(t.Context(), `
		SELECT w.title, w.status, w.content_rating, w.content_rating_age IS NULL AND w.advisory_age IS NULL,
		       w.created_at = e.created_at,
		       (SELECT count(*) FROM item_people WHERE content_id = w.content_id AND kind = 8),
		       (SELECT count(*) FROM item_people WHERE content_id = w.content_id AND kind = 7)
		FROM media_items w, media_items e WHERE w.content_id = $1 AND e.content_id = $2`, workID, first).
		Scan(&got.Title, &got.Status, &got.Rating, &got.Unrated, &got.Dated, &got.Narrators, &got.Authors); err != nil {
		t.Fatal(err)
	}
	if got.Title != "Long Road, Illustrated" || got.Status != "matched" || !got.Dated || got.Narrators != 2 || got.Authors != 1 {
		t.Fatalf("work = %+v, want the ebook's title and author, the oldest edition's date, both narrators, and status matched", got)
	}

	// The first edition was alone when it was linked; from here on, another
	// pass must find nothing to do.
	s.ensure(first)
	stamp := func() []string {
		return s.strings(`SELECT updated_at::text FROM media_items WHERE content_id = $1 UNION ALL
			SELECT updated_at::text FROM book_editions WHERE work_content_id = $1`, workID)
	}
	before := stamp()
	s.ensure(ebook)
	s.ensure(first)
	if after := stamp(); !slices.Equal(before, after) {
		t.Fatalf("repeated EnsureWork wrote again: %q then %q", before, after)
	}
}

// An edition has one ISBN: its own, or else the one that its files gave last.
// What they gave before ties nothing any more.
func TestEnsureWorkReadsOneISBNOfAnEditionDB(t *testing.T) {
	s := newShelf(t)
	isbn := func(n int) map[string]string { return map[string]string{"isbn": s.isbn(n)} }
	own, first, last := s.add(book{kind: kindEbook, title: "Harbor", ids: isbn(1)}), s.add(book{kind: kindEbook, title: "Lanterns", ids: isbn(2)}), s.add(book{kind: kindEbook, title: "Tides", ids: isbn(3)})
	matched := s.add(book{title: "Harbor (Unabridged)", ids: isbn(1), fileISBN: s.isbn(2)})
	twice := s.add(book{title: "The Tides", fileISBN: s.isbn(3)})
	s.readISBN(twice, "/"+s.tag+"/other", s.isbn(2))
	s.exec(`UPDATE book_info_files SET updated_at = updated_at - interval '1 hour' WHERE content_id = $1 AND isbn = $2`, twice, s.isbn(2))
	for _, id := range []string{own, first, last, matched, twice} {
		s.ensure(id)
	}
	s.wantGroups([]string{own, matched}, []string{first}, []string{last, twice})
}

// A copied rating would decide access for every edition of the book.
func TestEnsureWorkNeverCopiesRatingsDB(t *testing.T) {
	s := newShelf(t)
	id := s.add(book{title: "Night Walk", author: "Ada Marsh"})
	s.exec(`UPDATE media_items SET content_rating = 'NC-17', content_rating_age = 18, advisory_age = 18, advisory_source = 'test' WHERE content_id = $1`, id)
	workID := s.ensure(id)
	var rated bool
	s.scan(&rated, `SELECT content_rating <> '' OR content_rating_age IS NOT NULL OR advisory_age IS NOT NULL OR advisory_source IS NOT NULL
		FROM media_items WHERE content_id = $1`, workID)
	if rated {
		t.Fatal("the work took its edition's rating")
	}
}

func TestEnsureWorkKeepsDifferentBooksApartDB(t *testing.T) {
	s := newShelf(t)
	one := s.add(book{title: "Roads", author: "Ada Marsh", series: "Roads", index: 1})
	two := s.add(book{title: "Roads: The Second Mile", author: "Ada Marsh", series: "Roads", index: 2})
	// The franchise name as the title of a later volume.
	three := s.add(book{title: "Roads", author: "Ada Marsh", series: "Roads", index: 3})
	// One title and author, but two works in the same catalog.
	left := s.add(book{title: "Harbor", author: "Ada Marsh", openLibrary: 1})
	right := s.add(book{title: "Harbor", author: "Ada Marsh", openLibrary: 2})
	// A pair an admin called different books, although an ID says otherwise.
	mine := s.add(book{title: "Lanterns", author: "Ada Marsh", openLibrary: 3})
	other := s.add(book{title: "Lanterns", author: "Ada Marsh", openLibrary: 3})
	s.exec(`INSERT INTO literary_work_match_decisions (source_content_id, target_content_id, decision) VALUES ($1, $2, 'ignored')`, other, mine)
	// Stores reuse an ASIN across formats, so it links nothing.
	asin := map[string]string{"asin": "B" + s.tag[:9]}
	audio := s.add(book{title: "Tides", author: "Ada Marsh", ids: asin})
	kindle := s.add(book{kind: kindEbook, title: "Embers", author: "Ada Marsh", ids: asin})
	all := []string{one, two, three, left, right, mine, other, audio, kindle}
	for range 2 {
		for _, id := range all {
			s.ensure(id)
		}
		s.wantGroups([]string{one}, []string{two}, []string{three}, []string{left}, []string{right}, []string{mine}, []string{other}, []string{audio}, []string{kindle})
	}
	if s.workOf(left) != s.openLibraryID(1) || s.workOf(right) != s.openLibraryID(2) {
		t.Fatalf("works = %s and %s, want each edition's OpenLibrary work", s.workOf(left), s.workOf(right))
	}
}

// Volumes of a series can carry one ISBN. After one is deleted, the next to come
// has nothing of what people said about it. The same book does when it returns.
func TestDeletedBookKeepsItsIDDB(t *testing.T) {
	s := newShelf(t)
	volume := func(title string, index float64) string {
		return s.add(book{title: title, author: "Ada Marsh", series: "Roads", index: index, fileISBN: s.isbn(1)})
	}
	first, second := volume("Harbor", 1), volume("Tides", 2)
	s.ensure(second)
	firstBook := s.ensure(first)
	s.favorite(firstBook)
	s.exec(`DELETE FROM media_items WHERE content_id = $1`, first)
	if third := s.ensure(volume("Lanterns", 3)); third == firstBook {
		t.Fatal("a new volume has the ID of a deleted one, and its favorite")
	}
	if back := s.ensure(volume("Harbor", 1)); back != firstBook {
		t.Fatalf("the deleted book came back as %s, want %s", back, firstBook)
	}
}

// Rule 4 joins an audiobook and an ebook whose titles differ, only in a folder
// that holds just those two.
func TestEnsureWorkLinksTitleFolderPairDB(t *testing.T) {
	s := newShelf(t)
	audio := s.add(book{title: "Long Road (Unabridged)", author: "Ada Marsh", path: "Marsh/The Long Road/audio.m4b"})
	ebook := s.add(book{kind: kindEbook, title: "The Long Road", author: "Ada Marsh", path: "Marsh/The Long Road/book.epub"})
	// The same shape in the author's folder says nothing about the titles.
	loose := s.add(book{title: "Harbor", author: "Ben Ford", path: "Ben Ford " + s.tag + "/harbor.m4b"})
	looseEbook := s.add(book{kind: kindEbook, title: "Lanterns", author: "Ben Ford", path: "Ben Ford " + s.tag + "/lanterns.epub"})
	// Either book leads to the other when one is a folder down.
	nested := s.add(book{title: "Tides (Unabridged)", author: "Ada Marsh", path: "Marsh/Tides/audio/book.m4b"})
	above := s.add(book{kind: kindEbook, title: "Tides", author: "Ada Marsh", path: "Marsh/Tides/book.epub"})
	for _, id := range []string{audio, ebook, loose, looseEbook, nested, above, nested} {
		s.ensure(id)
		if id == nested {
			s.wantTogether(nested, above)
		}
	}
	s.wantGroups([]string{audio, ebook}, []string{loose}, []string{looseEbook}, []string{nested, above})

	// Another book in the folder parts the two, once it is processed.
	third := s.add(book{kind: kindEbook, title: "Embers", author: "Cleo Hart", path: "Marsh/The Long Road/embers.epub"})
	s.ensure(third)
	s.wantGroups([]string{audio}, []string{ebook}, []string{third}, []string{loose}, []string{looseEbook}, []string{nested, above})
}

func TestEnsureWorkPromotesAndMergesDB(t *testing.T) {
	s := newShelf(t)
	audio := s.add(book{title: "The Long Road", author: "Ada Marsh"})
	ebook := s.add(book{kind: kindEbook, title: "The Long Road", author: "Ada Marsh"})
	s.ensure(audio)
	local := s.ensure(ebook)
	if !contentid.IsLocal(local) {
		t.Fatalf("work = %s, want a local ID", local)
	}
	s.favorite(local)

	// A provider names the work: the local ID is promoted, and what points at
	// the book follows.
	s.claim(audio, 1, "7")
	if got := s.ensure(audio); got != s.openLibraryID(1) {
		t.Fatalf("promoted work = %s, want %s", got, s.openLibraryID(1))
	}
	s.wantGroups([]string{audio, ebook})
	if got := s.favorites(); !slices.Equal(got, []string{s.openLibraryID(1)}) {
		t.Fatalf("favorites after the promotion = %q", got)
	}

	// A refresh that answers with another work leaves the ID alone, also when
	// another book has that ID.
	other := s.add(book{title: "Harbor", author: "Ada Marsh", openLibrary: 2})
	s.ensure(other)
	s.claim(audio, 2, "7")
	if got := s.ensure(audio); got != s.openLibraryID(1) {
		t.Fatalf("work after a refresh = %s, want it to keep %s", got, s.openLibraryID(1))
	}
	s.wantGroups([]string{audio, ebook}, []string{other})
	// A corrected ID in the file moves it.
	s.claim(audio, 3, claimSourceFile)
	if got := s.ensure(audio); got != s.openLibraryID(3) {
		t.Fatalf("work after a file correction = %s, want %s", got, s.openLibraryID(3))
	}

	// The corrected ID already belongs to a book: the two merge, with both
	// editions and the favorite.
	narration := s.add(book{title: "Another Name", author: "Someone", openLibrary: 4})
	s.ensure(narration)
	s.claim(audio, 4, claimSourceFile)
	s.ensure(audio)
	s.wantGroups([]string{audio, ebook, narration}, []string{other})
	if got := s.favorites(); s.workOf(audio) != s.openLibraryID(4) || !slices.Equal(got, []string{s.openLibraryID(4)}) {
		t.Fatalf("merged work = %s with favorites %q, want both on %s", s.workOf(audio), got, s.openLibraryID(4))
	}
}

// What people keep on a book is about its editions, so no other edition takes it
// over by naming the book's ID, not even while the book's own files are away.
func TestEnsureWorkKeepsBooksWithTheirEditionsDB(t *testing.T) {
	s := newShelf(t)
	first := s.add(book{title: "The Long Road", author: "Ada Marsh", openLibrary: 1, source: "7"})
	second := s.add(book{title: "Harbor", author: "Ada Marsh"})
	road, harbor := s.ensure(first), s.ensure(second)
	s.favorite(road)
	s.exec(`UPDATE book_editions SET link_source = 'manual' WHERE edition_content_id = $1`, second)
	s.exec(`DELETE FROM media_item_libraries WHERE content_id = $1`, second)

	// A refresh gives the first book another ID, and new editions have the ID of
	// one book and the title of the other.
	s.claim(first, 2, "7")
	newRoad := s.add(book{title: "Lanterns", author: "Ada Marsh", openLibrary: 1})
	newHarbor := s.add(book{title: "Harbor", author: "Ada Marsh"})
	for _, id := range []string{newRoad, newHarbor, first} {
		s.ensure(id)
	}
	if got := []string{s.workOf(first), s.workOf(second)}; !slices.Equal(got, []string{road, harbor}) {
		t.Fatalf("books of the first editions = %q, want them to keep %q", got, []string{road, harbor})
	}
	s.wantGroups([]string{first}, []string{newRoad}, []string{second, newHarbor})
}

// A new recording replaces one that shares a folder with an ebook, while the
// library hides its ebooks. The missing file does not count there any more, so
// the new one is the ebook's. The ebook has its file, so the book and its
// favorites stay with it when the old item is deleted.
func TestReplacedFileKeepsTheBookDB(t *testing.T) {
	s := newShelf(t)
	ebook := s.add(book{kind: kindEbook, title: "The Long Road", author: "Ada Marsh", path: "Marsh/The Long Road/book.epub"})
	old := s.add(book{title: "Long Road (Unabridged)", author: "Ada Marsh", path: "Marsh/The Long Road/old.m4b", openLibrary: 1})
	workID := s.ensure(old)
	s.wantGroups([]string{ebook, old})
	s.favorite(workID)

	s.exec(`UPDATE media_files SET missing_since = now() WHERE content_id = $1`, old)
	s.ensure(ebook)
	s.wantTogether(ebook, old)
	s.exec(`DELETE FROM media_item_libraries WHERE content_id = ANY($1)`, []string{ebook, old})
	replaced := s.add(book{title: "Long Road (New Recording)", author: "Ada Marsh", path: "Marsh/The Long Road/new.m4b"})
	s.ensure(replaced)
	s.wantTogether(ebook, replaced)
	s.exec(`DELETE FROM media_items WHERE content_id = $1`, old)
	s.ensure(replaced)
	s.wantGroups([]string{ebook, replaced})
	if got := s.favorites(); s.workOf(replaced) != workID || !slices.Equal(got, []string{workID}) {
		t.Fatalf("new file is in %s with favorites on %q, want both on %s", s.workOf(replaced), got, workID)
	}
}

// When Match merges an edition into another, the favorite of its book follows
// to the other's book instead of staying on an ID that goes away.
func TestItemMergeKeepsTheBookDB(t *testing.T) {
	s := newShelf(t)
	from := s.add(book{title: "The Long Road", author: "Ada Marsh"})
	to := s.add(book{title: "Harbor", author: "Ada Marsh"})
	fromBook, toBook := s.ensure(from), s.ensure(to)
	s.favorite(fromBook)
	tx := s.begin()
	if err := tx.merge(from, to); err != nil {
		t.Fatal(err)
	}
	tx.commit()
	if got := s.favorites(); !slices.Equal(got, []string{toBook}) {
		t.Fatalf("favorite is on %q, want the surviving edition's book %s", got, toBook)
	}
	s.wantGroups([]string{to})
}

// An Identify may re-anchor a book once. Later refreshes keep what it chose.
func TestEnsureWorkFollowsIdentifyDB(t *testing.T) {
	s := newShelf(t)
	id := s.add(book{title: "The Long Road", author: "Ada Marsh", openLibrary: 1, source: "7"})
	s.ensure(id)
	s.claim(id, 2, "7")
	s.exec(`UPDATE media_items SET identity_chosen_at = now() WHERE content_id = $1`, id)
	if got := s.ensure(id); got != s.openLibraryID(2) {
		t.Fatalf("work after an Identify = %s, want %s", got, s.openLibraryID(2))
	}
	s.claim(id, 3, "7")
	if got := s.ensure(id); got != s.openLibraryID(2) {
		t.Fatalf("work after a later refresh = %s, want it to keep %s", got, s.openLibraryID(2))
	}
}

func TestEnsureWorkReevaluatesLinksDB(t *testing.T) {
	s := newShelf(t)
	first := s.add(book{title: "One Name", author: "Ada Marsh", openLibrary: 1})
	second := s.add(book{title: "Another Name", author: "Ada Marsh", openLibrary: 1})
	held := s.add(book{title: "Third Name", author: "Ada Marsh", openLibrary: 1})
	for _, id := range []string{first, second, held} {
		s.ensure(id)
	}
	s.wantGroups([]string{first, second, held})
	s.exec(`UPDATE book_editions SET link_source = 'manual' WHERE edition_content_id = $1`, held)
	// Both lose the ID that linked them. Only the automatic link goes.
	s.exec(`DELETE FROM media_item_work_ids WHERE content_id = ANY($1)`, []string{second, held})
	s.ensure(second)
	s.ensure(held)
	s.wantGroups([]string{first, held}, []string{second})
	// Alone again, it joins the book its new ID names, and its old work goes.
	s.claim(second, 1, "7")
	s.ensure(second)
	s.wantGroups([]string{first, second, held})
}

// A shared ID would merge two books, but an admin put an edition in each.
func TestEnsureWorkNeverMovesManualLinksDB(t *testing.T) {
	s := newShelf(t)
	first := s.add(book{title: "Harbor", author: "Ada Marsh", openLibrary: 1})
	second := s.add(book{title: "The Long Road", author: "Ada Marsh"})
	works := []string{s.ensure(first), s.ensure(second)}
	s.exec(`UPDATE book_editions SET link_source = 'manual' WHERE edition_content_id = ANY($1)`, []string{first, second})
	s.claim(second, 1, "7")
	if got := []string{s.ensure(first), s.ensure(second)}; !slices.Equal(got, works) {
		t.Fatalf("manually linked editions moved from %q to %q", works, got)
	}
}

// Servers that scan the editions of one book at the same moment must end with
// one work, without a deadlock. Twelve calls per round wait for each other's
// locks, so this takes a second or two.
func TestEnsureWorkConvergesAcrossServersDB(t *testing.T) {
	const rounds = 4
	s := newShelf(t)
	for round := range rounds {
		title := fmt.Sprintf("Round %d", round)
		var ids []string
		for i := range 6 {
			b := book{title: title, author: "Ada Marsh"}
			switch {
			case i == 1:
				b.kind = kindEbook
			case i >= 4:
				// Two that only the catalog ID ties to the rest.
				b.title, b.openLibrary = fmt.Sprintf("%s, retitled %d", title, i), round+1
			case i == 3:
				b.openLibrary = round + 1
			}
			ids = append(ids, s.add(b))
		}
		var wg sync.WaitGroup
		start := make(chan struct{})
		errs := make([]error, 2*len(ids))
		for server := range 2 {
			for i, id := range ids {
				wg.Go(func() {
					<-start
					_, errs[server*len(ids)+i] = s.service.EnsureWork(context.Background(), id)
				})
			}
		}
		close(start)
		wg.Wait()
		for _, err := range errs {
			if err != nil {
				t.Fatal(err)
			}
		}
		first := s.workOf(ids[0])
		for _, id := range ids[1:] {
			if got := s.workOf(id); got == "" || got != first {
				t.Fatalf("round %d: editions ended in works %q and %q", round, first, got)
			}
		}
		if first != s.openLibraryID(round+1) {
			t.Fatalf("round %d: work = %s, want %s", round, first, s.openLibraryID(round+1))
		}
	}
	var works int
	s.scan(&works, `SELECT count(*) FROM media_items w JOIN media_item_libraries mil USING (content_id)
		WHERE w.type = 'book' AND mil.media_folder_id = $1`, s.library)
	if works != rounds {
		t.Fatalf("%d works for %d books", works, rounds)
	}
}

// txn is a transaction a test holds open beside another one.
type txn struct {
	pgx.Tx
	s   *shelf
	pid int
}

func (s *shelf) begin() *txn {
	s.t.Helper()
	tx, err := s.pool.Begin(context.Background())
	if err != nil {
		s.t.Fatal(err)
	}
	s.t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	x := &txn{Tx: tx, s: s}
	if err := tx.QueryRow(context.Background(), `SELECT pg_backend_pid()`).Scan(&x.pid); err != nil {
		s.t.Fatal(err)
	}
	return x
}

func (x *txn) run(sql string, args ...any) {
	x.s.t.Helper()
	if _, err := x.Exec(context.Background(), sql, args...); err != nil {
		x.s.t.Fatalf("%s: %v", sql, err)
	}
}

// ensure is EnsureWork inside this transaction. Like that one, it starts over
// when another writer is in the way: a test of the file store can hold
// book_state_moves for a moment.
func (x *txn) ensure(id string) (workID string, err error) {
	ctx := context.Background()
	err = retrying(ctx, func() error {
		return pgx.BeginFunc(ctx, x, func(tx pgx.Tx) (err error) {
			works, err := x.s.service.ensureTx(ctx, tx, id)
			if err == nil {
				workID = works[0]
			}
			return err
		})
	})
	return workID, err
}

func (x *txn) commit() {
	x.s.t.Helper()
	if err := x.Commit(context.Background()); err != nil {
		x.s.t.Fatal(err)
	}
}

// merge does to the books what an item merge does.
func (x *txn) merge(from, to string) error {
	if err := catalog.MoveBookLinksTx(context.Background(), x, from, to); err != nil {
		return err
	}
	_, err := x.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = $1`, from)
	return err
}

// blocks starts fn, which must end up waiting for a lock another transaction
// holds, and returns its result once that one let go.
func (x *txn) blocks(fn func() error) (wait func() error) {
	x.s.t.Helper()
	done := make(chan error, 1)
	go func() { done <- fn() }()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(2 * time.Millisecond) { //nolint:forbidigo // polls pg_blocking_pids, which cannot be waited on
		var waiting bool
		x.s.scan(&waiting, `SELECT cardinality(pg_blocking_pids($1)) > 0`, x.pid)
		if waiting {
			return func() error { return <-done }
		}
		if len(done) > 0 || time.Now().After(deadline) {
			x.s.t.Fatal("the transaction did not wait")
		}
	}
}

func (s *shelf) librariesOf(id string) []string {
	s.t.Helper()
	return s.strings(`SELECT mil.media_folder_id::text FROM media_item_libraries mil WHERE content_id = $1 ORDER BY mil.media_folder_id`, id)
}

// An edition enters or leaves a library while its book is being created. The
// trigger that would tell the work finds no link yet, so whichever transaction
// comes second must wait for the first and see what it did.
func TestNewWorkSeesRacingLibrariesDB(t *testing.T) {
	s := newShelf(t)
	elsewhere := s.addLibrary()
	leave, enter := `DELETE FROM media_item_libraries WHERE content_id = $1 AND media_folder_id = $2`,
		`INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`
	both := []string{fmt.Sprint(s.library), fmt.Sprint(elsewhere)}
	ctx := context.Background()
	for _, tt := range []struct {
		name, sql string
		want      []string
	}{{"leaving", leave, both[:1]}, {"entering", enter, both}} {
		add := func() string {
			id := s.add(book{title: tt.name + fmt.Sprint(s.added), author: "Ada Marsh"})
			if tt.sql == leave {
				s.exec(enter, id, elsewhere)
			}
			return id
		}

		// The library changes first.
		id := add()
		first, second := s.begin(), s.begin()
		first.run(tt.sql, id, elsewhere)
		var workID string
		wait := second.blocks(func() (err error) {
			workID, err = second.ensure(id)
			return err
		})
		first.commit()
		if err := wait(); err != nil {
			t.Fatalf("%s first: %v", tt.name, err)
		}
		second.commit()
		if got := s.librariesOf(workID); !slices.Equal(got, tt.want) {
			t.Fatalf("%s first: work is in libraries %q, want %q", tt.name, got, tt.want)
		}

		// The work is created first.
		id = add()
		first, second = s.begin(), s.begin()
		workID, err := first.ensure(id)
		if err != nil {
			t.Fatal(err)
		}
		wait = second.blocks(func() error {
			_, err := second.Exec(ctx, tt.sql, id, elsewhere)
			return err
		})
		first.commit()
		if err := wait(); err != nil {
			t.Fatalf("%s second: %v", tt.name, err)
		}
		second.commit()
		if got := s.librariesOf(workID); !slices.Equal(got, tt.want) {
			t.Fatalf("%s second: work is in libraries %q, want %q", tt.name, got, tt.want)
		}
	}
}

// Every other writer goes from an edition or a membership to the work, through
// the triggers, and EnsureWork the other way. It must give way, not deadlock:
// PostgreSQL could stop the other writer, which would lose a delete.
func TestEnsureWorkGivesWayToOtherWritersDB(t *testing.T) {
	s := newShelf(t)
	linked := s.add(book{title: "The Long Road", author: "Ada Marsh"})
	other := s.add(book{title: "The Long Road", author: "Ada Marsh"})
	workID := s.ensure(linked)
	fresh := s.add(book{title: "The Long Road", author: "Ada Marsh"})
	ctx := context.Background()
	for _, tt := range []struct {
		name          string
		holds, blocks string
	}{
		{"removing memberships", `DELETE FROM media_item_libraries WHERE content_id = $1`, `DELETE FROM media_item_libraries WHERE content_id = $1`},
		{"deleting an edition", `SELECT 1 FROM media_items WHERE content_id = $1 FOR UPDATE`, `DELETE FROM media_items WHERE content_id = $1`},
	} {
		// The writer holds one edition's row. EnsureWork holds the work and
		// waits for that row, and then the writer waits for the work.
		writer, ensure := s.begin(), s.begin()
		// The writer looks for a deadlock first, and would be stopped by it.
		writer.run(`SET LOCAL deadlock_timeout = '500ms'`)
		writer.run(tt.holds, fresh)
		// It gets no further than that row, so nothing else can stop it.
		ensured := ensure.blocks(func() error {
			_, err := s.service.ensureTx(ctx, ensure, linked)
			_ = ensure.Rollback(ctx)
			return err
		})
		wrote := make(chan error, 1)
		go func() {
			_, err := writer.Exec(ctx, tt.blocks, other)
			wrote <- err
		}()
		if err := ensured(); err == nil || !retryable(err) {
			t.Fatalf("%s: EnsureWork = %v, want it to start over", tt.name, err)
		}
		if err := <-wrote; err != nil {
			t.Fatalf("%s: the other writer failed: %v", tt.name, err)
		}
		if err := writer.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if got := s.ensure(fresh); got != workID {
		t.Fatalf("work = %s once the writers were gone, want %s", got, workID)
	}
}

// A scan removes an edition, or takes it out of a library, while Match merges
// that edition. The scan goes from there to the book, so the merge must too, or
// PostgreSQL aborts one of them.
func TestItemMergeAndRemovalDoNotDeadlockDB(t *testing.T) {
	s := newShelf(t)
	from := s.add(book{title: "The Long Road", author: "Ada Marsh"})
	to := s.add(book{title: "Harbor", author: "Ada Marsh"})
	s.ensure(from)
	s.ensure(to)
	ctx := context.Background()
	for _, sql := range []string{
		`DELETE FROM media_item_libraries WHERE content_id = $1`,
		`DELETE FROM media_items WHERE content_id = $1`,
	} {
		for _, id := range []string{from, to} {
			merge, removal := s.begin(), s.begin()
			if err := catalog.MoveBookLinksTx(ctx, merge, from, to); err != nil {
				t.Fatal(err)
			}
			removed := removal.blocks(func() error {
				_, err := removal.Exec(ctx, sql, id)
				return err
			})
			_, mergeErr := merge.Exec(ctx, sql, id)
			_ = merge.Rollback(ctx)
			if err := errors.Join(mergeErr, removed()); err != nil {
				t.Fatalf("%s: %v", sql, err)
			}
			_ = removal.Rollback(ctx)
		}
	}
}

// Another writer holds a book for as long as EnsureWork tries. Later scans skip
// the edition as unchanged, so only the retry can still link it, or move it.
func TestFailedLinksAreTriedAgainDB(t *testing.T) {
	s := newShelf(t)
	road := s.add(book{title: "The Long Road", author: "Ada Marsh", openLibrary: 1})
	linked := s.add(book{title: "Harbor", author: "Ada Marsh"})
	fresh := s.add(book{kind: kindEbook, title: "The Long Road", author: "Ada Marsh"})
	s.ensure(road)
	s.ensure(linked)
	s.claim(linked, 1, claimSourceFile)

	writer := s.begin()
	writer.run(`SELECT 1 FROM media_items WHERE content_id = $1 FOR UPDATE`, s.workOf(road))
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	for _, id := range []string{linked, fresh} {
		if _, err := s.service.EnsureWork(ctx, id); err == nil {
			t.Fatal("EnsureWork linked an edition to a book that another writer holds")
		}
	}
	writer.commit()

	// Both wait, so they do not keep a scan from the editions after them.
	repair := func() {
		t.Helper()
		if err := s.service.LinkMissing(context.Background(), s.library); err != nil {
			t.Fatal(err)
		}
	}
	repair()
	if missing, err := s.service.EditionsWithoutWork(context.Background(), s.library, "", 1); err != nil || len(missing) > 0 {
		t.Fatalf("editions to link = %q, %v, want none while they wait", missing, err)
	}
	s.wantGroups([]string{road}, []string{linked})

	s.exec(`UPDATE book_link_retries SET next_attempt_at = now() WHERE edition_content_id = ANY($1)`, []string{linked, fresh})
	repair()
	s.wantGroups([]string{road, linked, fresh})
	if waiting := s.strings(`SELECT edition_content_id FROM book_link_retries WHERE edition_content_id = ANY($1)`, []string{linked, fresh}); len(waiting) > 0 {
		t.Fatalf("%q still wait after they were linked", waiting)
	}
}

// Two merges take the last two editions out of one book at the same time. The
// one that takes the last must move the book's favorites along.
func TestRacingMergesKeepBookStateDB(t *testing.T) {
	s := newShelf(t)
	first := s.add(book{title: "The Long Road", author: "Ada Marsh"})
	second := s.add(book{title: "The Long Road", author: "Ada Marsh"})
	into := []string{s.add(book{title: "Harbor", author: "Ada Marsh"}), s.add(book{title: "Lanterns", author: "Ada Marsh"})}
	s.ensure(first)
	from := s.workOf(second)
	target := []string{s.ensure(into[0]), s.ensure(into[1])}
	s.favorite(from)
	a, b := s.begin(), s.begin()
	if err := a.merge(first, into[0]); err != nil {
		t.Fatal(err)
	}
	wait := b.blocks(func() error { return b.merge(second, into[1]) })
	a.commit()
	if err := wait(); err != nil {
		t.Fatal(err)
	}
	b.commit()
	if got := s.favorites(); !slices.Equal(got, target[1:]) {
		t.Fatalf("favorite is on %q, want it on %s", got, target[1])
	}
}

// What other writers change on editions reaches the work at once: libraries,
// the cover, and the end of its last edition.
func TestWorkFollowsItsEditionsDB(t *testing.T) {
	s := newShelf(t)
	first := s.add(book{title: "The Long Road", author: "Ada Marsh"})
	second := s.add(book{kind: kindEbook, title: "The Long Road", author: "Ada Marsh"})
	s.ensure(first)
	workID := s.ensure(second)
	libraries := func() []string {
		return s.strings(`SELECT mil.media_folder_id::text FROM media_item_libraries mil WHERE content_id = $1 ORDER BY mil.media_folder_id`, workID)
	}
	want := func(ids ...int) {
		t.Helper()
		var text []string
		for _, id := range ids {
			text = append(text, fmt.Sprint(id))
		}
		if got := libraries(); !slices.Equal(got, text) {
			t.Fatalf("work is in libraries %q, want %q", got, text)
		}
	}
	elsewhere := s.addLibrary()
	s.exec(`INSERT INTO media_item_libraries (content_id, media_folder_id, first_seen_at) VALUES ($1, $2, '2001-01-01')`, second, elsewhere)
	want(s.library, elsewhere)
	var seen time.Time
	s.scan(&seen, `SELECT first_seen_at FROM media_item_libraries WHERE content_id = $1 AND media_folder_id = $2`, workID, elsewhere)
	if seen.Year() != 2001 {
		t.Fatalf("work was first seen in %v, want its edition's date", seen)
	}
	s.exec(`DELETE FROM media_item_libraries WHERE content_id = $1`, second)
	want(s.library)
	if err := s.service.RefreshPending(t.Context()); err != nil {
		t.Fatal(err)
	}

	// Artwork caching replaces the path after the work was refreshed.
	s.exec(`UPDATE media_items SET poster_path = 'local/a/original.webp', poster_thumbhash = 'x' WHERE content_id = $1`, first)
	var poster, source string
	s.scan(&poster, `SELECT poster_path FROM media_items WHERE content_id = $1`, workID)
	s.scan(&source, `SELECT poster_source_path FROM media_items WHERE content_id = $1`, workID)
	if poster != "local/a/original.webp" || source != "" {
		t.Fatalf("work poster = %q from %q, want the edition's path and no source of its own", poster, source)
	}

	// Losing the edition it showed, the work shows the other.
	s.exec(`INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, second, s.library)
	s.exec(`UPDATE media_items SET title = 'The Long Road (Ebook)' WHERE content_id = $1`, second)
	s.exec(`DELETE FROM media_items WHERE content_id = $1`, first)
	if err := s.service.RefreshPending(t.Context()); err != nil {
		t.Fatal(err)
	}
	var title string
	s.scan(&title, `SELECT title FROM media_items WHERE content_id = $1`, workID)
	if title != "The Long Road (Ebook)" {
		t.Fatalf("work title = %q after its source edition was deleted", title)
	}
	// Deleting an edition the work does not show takes its library and its
	// narrator off the work as well.
	third := s.add(book{title: "The Long Road (Ebook)", author: "Ada Marsh", narrator: "Nell Reed"})
	s.exec(`INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, third, elsewhere)
	s.ensure(third)
	want(s.library, elsewhere)
	s.exec(`DELETE FROM media_items WHERE content_id = $1`, third)
	want(s.library)
	if err := s.service.RefreshPending(t.Context()); err != nil {
		t.Fatal(err)
	}
	if narrators := s.strings(`SELECT person_id::text FROM item_people WHERE content_id = $1 AND kind = 8`, workID); len(narrators) != 0 {
		t.Fatalf("the work still credits %q, the narrator of a deleted edition", narrators)
	}
	s.exec(`DELETE FROM media_items WHERE content_id = $1`, second)
	var works int
	s.scan(&works, `SELECT count(*) FROM media_items WHERE content_id = $1`, workID)
	if works != 0 {
		t.Fatal("the work outlived its last edition")
	}
}

// A format change can leave more books waiting than one batch reads.
func TestRefreshPendingWorksOffEveryBatchDB(t *testing.T) {
	s := newShelf(t)
	var works []string
	for i := range 5 {
		works = append(works, s.ensure(s.add(book{title: fmt.Sprintf("Book %d of %s", i, s.tag), author: "Ada Marsh", series: "Roads", index: float64(i + 1)})))
	}
	s.exec(`UPDATE book_works SET source_edition_id = NULL WHERE work_content_id = ANY($1)`, works)
	s.service.batch = 2
	if err := s.service.RefreshPending(t.Context()); err != nil {
		t.Fatal(err)
	}
	if waiting := s.strings(`SELECT work_content_id FROM book_works WHERE work_content_id = ANY($1) AND source_edition_id IS NULL`, works); len(waiting) > 0 {
		t.Fatalf("%d of %d books still wait for a refresh", len(waiting), len(works))
	}
}

// The search documents of a book and of its editions depend on their links. A new link
// queues the book, which stands for all of its editions, and the end of one queues the
// edition too, or that would stay listed twice, or not at all, until the index is rebuilt.
func TestSearchIndexHearsOfLinkedEditionsDB(t *testing.T) {
	s := newShelf(t)
	first := s.add(book{title: "The Long Road", author: "Ada Marsh"})
	second := s.add(book{kind: kindEbook, title: "The Long Road", author: "Ada Marsh"})
	// The setting is the server's, so only this transaction sees it.
	tx := s.begin()
	tx.run(`INSERT INTO server_settings (key, value) VALUES ('catalog.search.provider', 'meilisearch') ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value`)
	queued := func() []string {
		t.Helper()
		rows, err := tx.Query(t.Context(), `WITH mine AS (
				DELETE FROM catalog_search_index_events
				WHERE content_id LIKE $1 OR content_id IN (SELECT work_content_id FROM book_editions WHERE edition_content_id LIKE $1) RETURNING content_id)
			SELECT DISTINCT content_id FROM mine ORDER BY 1`, s.tag+"%")
		if err != nil {
			t.Fatal(err)
		}
		ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			t.Fatal(err)
		}
		return ids
	}
	ensure := func() (workID string) {
		t.Helper()
		workID, err := tx.ensure(first)
		if err != nil {
			t.Fatal(err)
		}
		return workID
	}
	workID := ensure()
	if got := queued(); !slices.Equal(got, []string{workID}) {
		t.Fatalf("queued for a new link = %q, want the book", got)
	}
	ensure()
	if got := queued(); len(got) > 0 {
		t.Fatalf("queued again for links that are there = %q", got)
	}
	tx.run(`DELETE FROM media_items WHERE content_id = $1`, workID)
	if got := queued(); !slices.Equal(got, []string{first, second}) {
		t.Fatalf("editions queued when their book is gone = %q, want both", got)
	}
}

// An admin's edit of the book, and their choice of edition, survive a refresh.
func TestEnsureWorkKeepsAdminEditsDB(t *testing.T) {
	s := newShelf(t)
	first := s.add(book{title: "The Long Road", author: "Ada Marsh", series: "Roads", index: 1})
	second := s.add(book{title: "The Long Road", author: "Ada Marsh"})
	s.exec(`UPDATE media_items SET overview = 'Second.' WHERE content_id = $1`, second)
	s.ensure(first)
	workID := s.ensure(second)
	s.exec(`UPDATE media_items SET title = 'Edited', locked_fields = '{0,18}' WHERE content_id = $1`, workID)
	s.exec(`UPDATE book_works SET chosen_edition_id = $2 WHERE work_content_id = $1`, workID, second)
	s.ensure(first)
	got := s.strings(`SELECT w.title || '|' || w.overview || '|' || COALESCE(bs.series_index::text, '')
		FROM media_items w LEFT JOIN book_series bs USING (content_id) WHERE w.content_id = $1`, workID)
	if !slices.Equal(got, []string{"Edited|Second.|1"}) {
		t.Fatalf("work = %q, want the edited title, the chosen edition's text and the locked series", got)
	}
}
