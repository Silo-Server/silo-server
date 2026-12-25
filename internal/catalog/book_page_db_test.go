package catalog_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/bookworks"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/scanner"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

// bookTable is books on the test database, linked and described by bookworks as
// on a server.
type bookTable struct {
	t         *testing.T
	pool      *pgxpool.Pool
	works     *bookworks.Service
	details   *catalog.DetailService
	tag       string
	userID    int
	libraries map[string]int
	people    int64
	added     int
	worlds    int
}

func newBookTable(t *testing.T) *bookTable {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	config, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	config.ConnConfig.RuntimeParams["jit"] = "off" // As on a server.
	pool, err := pgxpool.NewWithConfig(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	b := &bookTable{t: t, pool: pool, works: bookworks.NewService(pool), people: time.Now().UnixNano(), libraries: map[string]int{}}
	b.tag = fmt.Sprintf("table%d", b.people)
	t.Cleanup(func() {
		for _, sql := range []string{
			`DELETE FROM media_items WHERE content_id LIKE $1 || '%'`, `DELETE FROM media_folders WHERE name LIKE $1 || '%'`,
			`DELETE FROM people WHERE name LIKE '%' || $1 || '%'`, `DELETE FROM users WHERE username = $1`,
		} {
			if _, err := pool.Exec(context.Background(), sql, b.tag); err != nil {
				t.Errorf("cleaning up: %v", err)
			}
		}
	})
	for _, library := range []string{"open", "closed"} {
		b.libraries[library] = b.number(`INSERT INTO media_folders (type, name, enabled) VALUES ('books', $1, true) RETURNING id`, b.tag+library)
	}
	b.userID = b.number(`INSERT INTO users (username, password_hash, role) VALUES ($1, '', 'user') RETURNING id`, b.tag)
	b.exec(`INSERT INTO user_profiles (id, user_id, name) VALUES ('reader', $1, 'reader')`, b.userID)

	b.details = catalog.NewDetailService(catalog.NewItemRepository(pool), catalog.NewEpisodeRepository(pool), catalog.NewSeasonRepository(pool),
		catalog.NewPersonRepository(pool), scanner.NewFileRepository(pool))
	b.details.SetUserStoreProvider(pgstore.NewPostgresProvider(pool))
	b.details.SetFolderRepository(catalog.NewFolderRepository(pool))
	return b
}

func (b *bookTable) exec(sql string, args ...any) {
	b.t.Helper()
	if _, err := b.pool.Exec(context.Background(), sql, args...); err != nil {
		b.t.Fatalf("%s: %v", sql, err)
	}
}

func (b *bookTable) number(sql string, args ...any) (n int) {
	b.t.Helper()
	if err := b.pool.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		b.t.Fatalf("%s: %v", sql, err)
	}
	return n
}

func (b *bookTable) id(name string) string { return b.tag + "-" + name }

// tableEdition is an edition whose every text starts with its name.
type tableEdition struct {
	name, kind, library, author, narrator, series string
	index                                         int
	genres                                        []string
	age                                           int
	tags                                          []string
	// matched is what makes bookworks prefer an edition as the book's source, and
	// bare, without a cover, what makes it prefer another.
	matched, bare bool
}

// add stores editions, oldest first, and links them to the book.
func (b *bookTable) add(book string, editions ...tableEdition) {
	b.t.Helper()
	b.exec(`INSERT INTO media_items (content_id, type, title) VALUES ($1, 'book', '')`, b.id(book))
	b.exec(`INSERT INTO book_works (work_content_id) VALUES ($1)`, b.id(book))
	for _, e := range editions {
		b.added++
		id, status := b.id(e.name), ""
		if e.matched {
			status = "matched"
		}
		if e.tags == nil {
			e.tags = []string{}
		}
		b.exec(`INSERT INTO media_items (content_id, type, status, title, sort_title, original_title, overview, tagline, poster_path, genres, studios,
				original_language, content_rating_age, advisory_age, custom_tags, year, created_at)
			VALUES ($1, $2, $3, $4 || ' title', $4 || ' sort title', $4 || ' original title', $4 || ' overview', $4 || ' tagline', CASE WHEN $9 THEN '' ELSE 'https://img.example/' || $4 || '.jpg' END,
				$5, ARRAY[$4 || ' publisher'], 'en', $6, $6, $7, 1900 + $8, now() - interval '1 day' + $8 * interval '1 minute')`,
			id, e.kind, status, e.name, e.genres, e.age, e.tags, b.added, e.bare)
		for kind, names := range map[models.PersonKind]string{models.PersonKindAuthor: e.author, models.PersonKindNarrator: e.narrator} {
			for name := range strings.SplitSeq(names, ", ") {
				if name == "" {
					continue
				}
				b.people++
				b.exec(`INSERT INTO people (id, name) VALUES ($1, $2) ON CONFLICT DO NOTHING`, b.people, name+b.tag)
				b.exec(`INSERT INTO item_people (id, content_id, person_id, kind) SELECT $1, $2, MIN(id), $3 FROM people WHERE name = $4`, b.people, id, int(kind), name+b.tag)
			}
		}
		if e.series != "" {
			b.exec(`INSERT INTO `+e.kind+`_series (content_id, series_name, series_index) VALUES ($1, $2, $3)`, id, e.series, e.index)
		}
		b.exec(`INSERT INTO media_item_provider_ids (content_id, provider, provider_id, item_type) VALUES ($1, 'isbn', $1 || ' isbn', $2)`, id, e.kind)
		if e.library != "" {
			b.exec(`INSERT INTO media_files (content_id, media_folder_id, file_path, file_size, duration) VALUES ($1, $2, '/' || $1, 1, 100)`, id, b.libraries[e.library])
			b.exec(`INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, id, b.libraries[e.library])
		}
		b.exec(`INSERT INTO book_editions (edition_content_id, work_content_id, link_source, created_at) VALUES ($1, $2, 'manual', now() - interval '1 day' + $3 * interval '1 minute')`,
			id, b.id(book), b.added)
		if e.library != "" {
			b.exec(`UPDATE media_item_libraries SET first_seen_at = now() WHERE content_id = $1`, id) // Gives the book the library.
		}
	}
	b.refresh(editions[0].name)
}

// refresh has bookworks describe the book of an edition again.
func (b *bookTable) refresh(edition string) {
	b.t.Helper()
	if _, err := b.works.EnsureWork(context.Background(), b.id(edition)); err != nil {
		b.t.Fatal(err)
	}
}

// source stores that the book has its text from the edition.
func (b *bookTable) source(book, edition string) {
	b.t.Helper()
	b.exec(`UPDATE book_works SET source_edition_id = $2 WHERE work_content_id = $1`, b.id(book), b.id(edition))
	b.exec(`UPDATE book_editions SET shown_order = CASE edition_content_id WHEN $2 THEN 1 ELSE 2 END WHERE work_content_id = $1`, b.id(book), b.id(edition))
}

func (b *bookTable) viewer(limit func(*catalog.AccessFilter)) catalog.AccessFilter {
	filter := catalog.AccessFilter{UserID: b.userID, ProfileID: "reader"}
	if limit != nil {
		limit(&filter)
	}
	return filter
}

// hidingRecording are the limits that each hide the edition named recording
// below, and no other edition except where the client has no audiobooks.
func (b *bookTable) hidingRecording() map[string]catalog.AccessFilter {
	return map[string]catalog.AccessFilter{
		"rating":           b.viewer(func(f *catalog.AccessFilter) { f.MaxContentRating = "PG-13" }),
		"advisory age":     b.viewer(func(f *catalog.AccessFilter) { f.MaxAdvisoryAge = 10 }),
		"tag":              b.viewer(func(f *catalog.AccessFilter) { f.MaturityLimits = f.WithExcludedTags([]string{"gore"}) }),
		"allowed library":  b.viewer(func(f *catalog.AccessFilter) { f.AllowedLibraryIDs = []int{b.libraries["open"]} }),
		"disabled library": b.viewer(func(f *catalog.AccessFilter) { f.DisabledLibraryIDs = []int{b.libraries["closed"]} }),
		"no audiobooks":    b.viewer(func(f *catalog.AccessFilter) { f.ExcludedMediaTypes = []string{"audiobook"} }),
	}
}

// addBooks stores the book of these tests: it shows the text of recording, which
// the limits of hidingRecording hide, and has a print and a second audiobook. The
// other books share its author, genre or series.
func (b *bookTable) addBooks() {
	b.add("book",
		tableEdition{name: "print", kind: "ebook", library: "open", author: "print author", series: "saga", index: 2, genres: []string{b.tag + " print genre", b.tag + " other genre"}, age: 8},
		tableEdition{name: "secret", kind: "audiobook", library: "closed", author: "shared author, secret author", narrator: "secret narrator", series: "secret saga", index: 7,
			genres: []string{b.tag + " secret genre"}, age: 17, tags: []string{"gore"}, matched: true},
		tableEdition{name: "second", kind: "audiobook", library: "open", author: "second author", narrator: "second narrator", genres: []string{b.tag + " print genre"}, age: 8})
	b.add("first of saga", tableEdition{name: "prequel", kind: "ebook", library: "open", author: "print author", series: "Saga", index: 1, age: 8},
		tableEdition{name: "prequel recording", kind: "audiobook", library: "open", author: "print author", series: "Saga", index: 1, age: 8})
	b.add("third of saga", tableEdition{name: "sequel recording", kind: "audiobook", library: "open", author: "third author", series: "Saga", index: 3, age: 8},
		tableEdition{name: "sequel", kind: "ebook", library: "open", author: "third author", series: "Saga", index: 3, age: 8})
	b.add("alike", tableEdition{name: "alike print", kind: "ebook", library: "open", author: "other author", genres: []string{b.tag + " print genre"}, age: 8})
	b.add("same author", tableEdition{name: "neighbour", kind: "ebook", library: "open", author: "shared author", age: 8})
	b.exec(`INSERT INTO library_collections (id, library_id, slug, title, collection_type) VALUES ($1, $2, $1, $1, 'manual')`, b.id("book"), b.libraries["open"])
	b.exec(`INSERT INTO library_collection_items (collection_id, media_item_id) VALUES ($1, $1)`, b.id("book"))
	b.exec(`INSERT INTO user_personal_collections (id, user_id, profile_id, name) VALUES ($1, $2, 'reader', $1)`, b.id("book"), b.userID)
	b.exec(`INSERT INTO user_personal_collection_items (user_id, collection_id, media_item_id) VALUES ($1, $2, $2)`, b.userID, b.id("book"))
}

// surfaces is every way the catalog shows the text or cover of a book.
func (b *bookTable) surfaces() map[string]func(context.Context, catalog.AccessFilter) (any, error) {
	ids := []string{b.id("book")}
	page := func(name string) func(context.Context, catalog.AccessFilter) (any, error) {
		return func(ctx context.Context, filter catalog.AccessFilter) (any, error) {
			detail, err := b.details.GetItemDetail(ctx, b.id(name), filter)
			if err != nil {
				return nil, err
			}
			return []any{detail, detail.Book}, nil
		}
	}
	stored := func(ctx context.Context) ([]*models.MediaItem, error) {
		return catalog.NewItemRepository(b.pool).GetByIDs(ctx, ids)
	}
	return map[string]func(context.Context, catalog.AccessFilter) (any, error){
		"its page":          page("book"),
		"an edition's page": page("print"),
		"an author's other": page("same author"),
		"a batch of details": func(ctx context.Context, f catalog.AccessFilter) (any, error) {
			return b.details.GetItemDetailsByIDs(ctx, ids, f)
		},
		"batch cards": func(ctx context.Context, f catalog.AccessFilter) (any, error) {
			return b.details.GetCatalogBatchCardsByIDs(ctx, ids, f)
		},
		"item cards": func(ctx context.Context, f catalog.AccessFilter) (any, error) {
			return b.details.GetItemCardsByIDs(ctx, ids, f)
		},
		"tab group": b.tabGroup,
		"list cards": func(ctx context.Context, f catalog.AccessFilter) (any, error) {
			items, err := stored(ctx)
			if err != nil {
				return nil, err
			}
			authors, err := catalog.ListBookAuthors(ctx, b.pool, items, 3, f)
			if err != nil {
				return nil, err
			}
			cards, err := b.details.LocalizeItemModels(ctx, items, f)
			return []any{cards, authors}, err
		},
		"home cards": func(ctx context.Context, f catalog.AccessFilter) (any, error) {
			items, err := stored(ctx)
			if err != nil {
				return nil, err
			}
			cards, _, err := b.details.LocalizeSectionItems(ctx, items, f)
			return cards, err
		},
		// Callers show their own items when these fail, so they must not.
		"cards that cannot be translated": func(ctx context.Context, f catalog.AccessFilter) (any, error) {
			items, err := stored(ctx)
			if err != nil {
				return nil, err
			}
			missing := -1
			f.PresentationLibraryID = &missing
			listed, listErr := b.details.LocalizeItemModels(ctx, items, f)
			home, _, homeErr := b.details.LocalizeSectionItems(ctx, items, f)
			return []any{listed, home}, errors.Join(listErr, homeErr)
		},
		"library collage": func(ctx context.Context, f catalog.AccessFilter) (any, error) {
			return catalog.NewLibraryCollectionRepository(b.pool).ListCollectionCollageSources(ctx, ids, f)
		},
		"personal collages": func(ctx context.Context, f catalog.AccessFilter) (any, error) {
			genre := "secret genre"
			if f.NarrowsCatalog() {
				genre = "print genre" // The smart one finds the book by what the viewer is shown.
			}
			return catalog.NewPersonalCollectionCollages(b.pool, nil).ListSources(ctx, b.userID, []catalog.PersonalCollectionDefinition{
				{ID: b.id("book"), CollectionType: "manual"},
				{ID: "smart", CollectionType: "smart", QueryDefinition: `{"match":"all","groups":[{"match":"all","rules":[{"field":"genre","op":"is","value":"` + b.tag + ` ` + genre + `"}]}]}`},
			}, f)
		},
	}
}

// tabGroup is the group of the Series tab that has the book in it.
func (b *bookTable) tabGroup(ctx context.Context, filter catalog.AccessFilter) (any, error) {
	groups, err := catalog.ListAudiobookGroups(ctx, b.pool, catalog.AudiobookGroupsQuery{
		LibraryID: b.libraries["open"], GroupBy: catalog.AudiobookGroupBySeries, CursorPaging: true,
	}, filter)
	return groups.Groups, err
}

// Nothing that a viewer is shown of a book comes from an edition they may not
// see: its text, cover, credits and series are those of the best edition they
// may. A viewer without limits, and one whose book has text an admin locked, sees
// the book's own.
func TestBookShowsNothingOfAHiddenEditionDB(t *testing.T) {
	b := newBookTable(t)
	b.addBooks()
	read := func(t *testing.T, name string, filter catalog.AccessFilter) string {
		t.Helper()
		shown, err := b.surfaces()[name](t.Context(), filter)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		dump, err := json.Marshal(shown)
		if err != nil {
			t.Fatal(err)
		}
		return strings.ReplaceAll(string(dump), b.tag, "")
	}
	for name := range b.surfaces() {
		if name == "an edition's page" {
			continue // It has that edition's own text, and rows of other books.
		}
		if shown := read(t, name, b.viewer(nil)); !strings.Contains(shown, "secret") {
			t.Errorf("without limits, %s does not show the edition the book has its text from:\n%s", name, shown)
		}
	}
	for limit, filter := range b.hidingRecording() {
		for name := range b.surfaces() {
			shown := read(t, name, filter)
			if at := strings.Index(shown, "secret"); at >= 0 {
				t.Errorf("limited by %s, %s shows the hidden edition: …%s", limit, name, shown[max(at-60, 0):min(at+60, len(shown))])
			}
			// The other book is by an author of the recording, and not of the ebook.
			if listed := strings.Contains(shown, "/print.jpg"); listed == (name == "an author's other") {
				t.Errorf("limited by %s, %s shows the cover of the ebook: %v\n%s", limit, name, listed, shown)
			}
		}
		page := read(t, "its page", filter)
		for _, text := range []string{`"title":"print title"`, `"print overview"`, `"print tagline"`, `print genre`, `print author`, `"SeriesName":"saga","SeriesIndex":2`} {
			if !strings.Contains(page, text) {
				t.Errorf("limited by %s, the page of the book has no %s:\n%s", limit, text, page)
			}
		}
	}

	// A page kept from before the book took its text from the ebook has the text of
	// the recording.
	kept, err := catalog.NewItemRepository(b.pool).GetByIDs(t.Context(), []string{b.id("book")})
	if err != nil || len(kept) != 1 || !strings.Contains(kept[0].Title, "secret") {
		t.Fatalf("the book before = %+v, %v", kept, err)
	}
	b.source("book", "print")
	b.exec(`UPDATE media_items book SET (title, sort_title, original_title, overview, tagline, genres, year, release_date, poster_path, poster_thumbhash)
		= (print.title, print.sort_title, print.original_title, print.overview, print.tagline, print.genres, print.year, print.release_date, print.poster_path, print.poster_thumbhash)
		FROM media_items print WHERE book.content_id = $1 AND print.content_id = $2`, b.id("book"), b.id("print"))
	for limit, filter := range b.hidingRecording() {
		shown := b.details.ShowBooksTo(t.Context(), kept, filter)[0]
		if dump := fmt.Sprintf("%+v", *shown); strings.Contains(dump, "secret") || !strings.Contains(shown.Title, "print") || shown.TextFrom != "" {
			t.Errorf("limited by %s, a kept page shows %s", limit, dump)
		}
	}
	b.source("book", "secret")

	// The book has no cover when that of the hidden edition is gone, and another
	// edition's stands in.
	b.exec(`UPDATE media_items SET poster_path = '' WHERE content_id = $1`, b.id("secret"))
	b.refresh("secret")
	for _, name := range []string{"library collage", "personal collages", "tab group"} {
		if shown := read(t, name, b.hidingRecording()["rating"]); !strings.Contains(shown, "/print.jpg") {
			t.Errorf("without a cover of its own, %s of the book has not the ebook's: %s", name, shown)
		}
	}

	// What an admin locked is theirs, not the edition's.
	b.exec(`UPDATE media_items SET title = 'admin title', poster_path = 'https://img.example/admin.jpg', locked_fields = '{0,14}' WHERE content_id = $1`, b.id("book"))
	page := read(t, "its page", b.hidingRecording()["rating"])
	if !strings.Contains(page, `"title":"admin title"`) || !strings.Contains(page, "/admin.jpg") || !strings.Contains(page, "print overview") {
		t.Errorf("the page of a book with a locked title and cover:\n%s", page)
	}
}

// The edition a book shows to a viewer who may not see its source is the one
// bookworks would make the source if that one were gone.
func TestShownEditionIsBookworksNextChoiceDB(t *testing.T) {
	b := newBookTable(t)
	random := rand.New(rand.NewPCG(7, 11))
	const books = 25
	for i := range books {
		var editions []tableEdition
		for j := range 2 + random.IntN(4) {
			editions = append(editions, tableEdition{
				name: fmt.Sprintf("edition-%d-%d", i, j), kind: []string{"audiobook", "ebook"}[random.IntN(2)],
				library: []string{"open", "closed", ""}[random.IntN(3)], matched: random.IntN(2) == 0, bare: random.IntN(2) == 0, age: 8,
			})
		}
		editions[random.IntN(len(editions))].library = "open"
		book := fmt.Sprintf("book-%d", i)
		b.add(book, editions...)
		if random.IntN(2) == 0 {
			b.exec(`UPDATE book_works SET chosen_edition_id = $2 WHERE work_content_id = $1`, b.id(book), b.id(editions[random.IntN(len(editions))].name))
			b.exec(`UPDATE book_works SET source_edition_id = NULL WHERE work_content_id = $1`, b.id(book))
		}
	}
	if err := b.works.RefreshPending(t.Context()); err != nil {
		t.Fatal(err)
	}
	sources := func() map[string]string {
		rows, err := b.pool.Query(t.Context(), `SELECT work_content_id, COALESCE(source_edition_id, '') FROM book_works WHERE work_content_id LIKE $1 || '%'`, b.tag)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		found := map[string]string{}
		for rows.Next() {
			var book, source string
			if err := rows.Scan(&book, &source); err != nil {
				t.Fatal(err)
			}
			found[book] = source
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return found
	}
	hidden := sources()
	var bookIDs []string
	for book, source := range hidden {
		bookIDs = append(bookIDs, book)
		b.exec(`UPDATE media_items SET custom_tags = '{gore}' WHERE content_id = $1`, source)
	}
	items, err := catalog.NewItemRepository(b.pool).GetByIDs(t.Context(), bookIDs)
	if err != nil || len(items) != books {
		t.Fatalf("%d books, %v", len(items), err)
	}
	shown := b.details.ShowBooksTo(t.Context(), items, b.hidingRecording()["tag"])

	for _, source := range hidden {
		b.exec(`DELETE FROM media_items WHERE content_id = $1`, source)
	}
	if err := b.works.RefreshPending(t.Context()); err != nil {
		t.Fatal(err)
	}
	chosen := sources()
	compared := 0
	for _, item := range shown {
		// bookworks does not describe a book again that is in no library.
		if chosen[item.ContentID] == "" {
			continue
		}
		compared++
		if item.TextFrom != chosen[item.ContentID] {
			t.Errorf("%s shows %q, and bookworks would choose %q", item.ContentID, item.TextFrom, chosen[item.ContentID])
		}
	}
	if compared < books/2 {
		t.Errorf("only %d of %d books have another edition in a library", compared, books)
	}
}

// The page of a book lists the editions a viewer may see, with what sets each
// apart and what the profile did with it, and names the one its play button
// opens.
func TestBookPageEditionsDB(t *testing.T) {
	b := newBookTable(t)
	b.addBooks()
	page := func(t *testing.T, filter catalog.AccessFilter) *catalog.ItemDetail {
		t.Helper()
		detail, err := b.details.GetItemDetail(t.Context(), b.id("book"), filter)
		if err != nil {
			t.Fatal(err)
		}
		return detail
	}
	editions := func(t *testing.T, filter catalog.AccessFilter) []catalog.BookEditionDetail {
		t.Helper()
		return page(t, filter).Book.Editions
	}
	// opens names what the main button of the page, and that of each format, opens.
	opens := func(t *testing.T, filter catalog.AccessFilter) string {
		t.Helper()
		detail := page(t, filter)
		names := []string{detail.PlayContentID, detail.Book.PlayContentIDs["audiobook"], detail.Book.PlayContentIDs["ebook"]}
		return strings.ReplaceAll(strings.Join(names, ","), b.tag+"-", "")
	}
	names := func(editions []catalog.BookEditionDetail) string {
		var names []string
		for _, edition := range editions {
			names = append(names, strings.TrimPrefix(edition.ContentID, b.tag+"-"))
		}
		return strings.Join(names, ",")
	}
	plays := func(t *testing.T, filter catalog.AccessFilter) string {
		t.Helper()
		return strings.TrimPrefix(page(t, filter).PlayContentID, b.tag+"-")
	}
	limited := b.hidingRecording()["rating"]

	if got := names(editions(t, b.viewer(nil))); got != "secret,second,print" {
		t.Errorf("without limits the editions are %s", got)
	}
	if got := names(editions(t, b.hidingRecording()["no audiobooks"])); got != "print" {
		t.Errorf("without audiobooks the editions are %s", got)
	}
	seen := editions(t, limited)
	if got := names(seen); got != "second,print" {
		t.Fatalf("a limited viewer's editions are %s", got)
	}
	second, printed := seen[0], seen[1]
	if printed.Title != "" || second.Title != "second title" {
		t.Errorf("titles %q and %q: want one only where it is not the book's", printed.Title, second.Title)
	}
	if second.Format != "audiobook" || second.Publisher != "second publisher" || second.Language != "en" || second.Year == 0 || second.ISBN != b.id("second isbn") ||
		second.PosterURL != "https://img.example/second.jpg" || len(second.Versions) != 1 || second.DurationSeconds != 100 || second.PageCount != 0 ||
		len(second.Narrators) != 1 || second.Narrators[0].Name != "second narrator"+b.tag {
		t.Errorf("the second recording is %+v", second)
	}
	if printed.PageCount != 100 || printed.DurationSeconds != 0 || len(printed.Narrators) != 0 {
		t.Errorf("the print is %+v", printed)
	}

	if got := plays(t, b.viewer(nil)); got != "secret" {
		t.Errorf("an unused book plays %s without limits, want the edition it shows", got)
	}
	if got := plays(t, limited); got != "second" {
		t.Errorf("an unused book plays %s, want the recording, though it shows the print to this viewer", got)
	}
	if everyone, few := opens(t, b.viewer(nil)), opens(t, limited); everyone != "secret,secret,print" || few != "second,second,print" {
		t.Errorf("the buttons of an unused book open %s without limits, and %s", everyone, few)
	}
	b.exec(`INSERT INTO user_watch_progress (user_id, profile_id, media_item_id, position_seconds, duration_seconds, updated_at) VALUES
		($1, 'reader', $2, 25, 100, now() - interval '1 hour'), ($1, 'reader', $3, 50, 100, now())`, b.userID, b.id("second"), b.id("secret"))
	if got := plays(t, limited); got != "second" {
		t.Errorf("the book plays %s, want the edition this viewer may see and used last", got)
	}
	if everyone, few := opens(t, b.viewer(nil)), opens(t, limited); everyone != "secret,secret,print" || few != "second,second,print" {
		t.Errorf("the buttons of a book someone listens to open %s without limits, and %s", everyone, few)
	}
	second = editions(t, limited)[0]
	if second.Played || second.ProgressRatio == nil || *second.ProgressRatio != 0.25 || second.PositionSeconds != 25 || second.LastUsedAt == nil {
		t.Errorf("the recording the profile is part way through is %+v", second)
	}
	b.exec(`UPDATE user_watch_progress SET completed = TRUE WHERE user_id = $1 AND media_item_id = $2`, b.userID, b.id("second"))
	if again := editions(t, limited)[0]; !again.Played || again.ProgressRatio == nil || again.PositionSeconds != 25 {
		t.Errorf("the finished recording that the profile plays again is %+v, want it finished and at 25 s", again)
	}
	b.exec(`UPDATE user_watch_progress SET completed = FALSE WHERE user_id = $1 AND media_item_id = $2`, b.userID, b.id("second"))
	b.exec(`INSERT INTO ebook_reader_progress (user_id, profile_id, content_id, file_id, location, progress, updated_at)
		SELECT $1, 'reader', content_id, id, '', 1, now() + interval '1 minute' FROM media_files WHERE content_id = $2`, b.userID, b.id("print"))
	if print := editions(t, limited)[1]; !print.Played || print.ProgressRatio != nil {
		t.Errorf("the ebook the profile read is %+v", print)
	}
	if got := plays(t, limited); got != "print" {
		t.Errorf("the book plays %s, want the ebook read last", got)
	}
	// An edition without a file the viewer may have stays on the page and does
	// not play.
	b.exec(`UPDATE media_files SET missing_since = now() WHERE content_id = $1`, b.id("print"))
	if got := plays(t, limited); got != "second" {
		t.Errorf("the book plays %s, want an edition with a file", got)
	}
	if got := opens(t, limited); got != "second,second," {
		t.Errorf("without the file of the ebook the buttons open %s", got)
	}
	if got := names(editions(t, limited)); got != "second,print" {
		t.Errorf("without the file of one, the editions are %s", got)
	}

	// The chapters of a recording count on through its files, as the profile's
	// position does.
	b.exec(`UPDATE media_files SET chapters = '[{"index":0,"title":"One","start_seconds":0,"end_seconds":40},{"index":1,"title":"Two","start_seconds":40}]' WHERE content_id = $1`, b.id("second"))
	b.exec(`INSERT INTO media_files (content_id, media_folder_id, file_path, file_size, duration, chapters) VALUES ($1, $2, '/' || $1 || ' part 2', 1, 50, '[{"index":0,"title":" ","start_seconds":10},{"index":1,"title":"Four","start_seconds":30}]')`,
		b.id("second"), b.libraries["open"])
	second = editions(t, limited)[0]
	var chapters []string
	for _, c := range second.Chapters {
		if len(second.Versions) != 2 || c.FileID != second.Versions[0].FileID && c.FileID != second.Versions[1].FileID {
			t.Fatalf("a chapter of file %d, and the files are %+v", c.FileID, second.Versions)
		}
		chapters = append(chapters, fmt.Sprintf("%s %v-%v", c.Title, c.StartSeconds, c.EndSeconds))
	}
	if got := strings.Join(chapters, ", "); second.DurationSeconds != 150 || got != "One 0-40, Two 40-100,  110-130, Four 130-150" {
		t.Errorf("a recording of %d s has the chapters %s", second.DurationSeconds, got)
	}
}

// The page of a book, a batch and a list name the same edition, and describe it by the
// files that the viewer may have. That holds in each library, and when an administrator
// keeps versions to the library that a title is opened from.
func TestBookIsTheSameInEveryScopeDB(t *testing.T) {
	b := newBookTable(t)
	b.libraries["forbidden"] = b.number(`INSERT INTO media_folders (type, name, enabled) VALUES ('books', $1, true) RETURNING id`, b.tag+"open")
	b.add("book", tableEdition{name: "recording", kind: "audiobook", library: "open", age: 8}, tableEdition{name: "print", kind: "ebook", library: "open", age: 8})
	for _, file := range []struct {
		edition, library string
		duration         int
	}{{"recording", "forbidden", 40000}, {"print", "closed", 300}, {"print", "forbidden", 914}} {
		b.exec(`INSERT INTO media_files (content_id, media_folder_id, file_path, file_size, duration) VALUES ($1, $2, '/' || $1 || $3, 1, $4)`, b.id(file.edition), b.libraries[file.library], file.library, file.duration)
		b.exec(`INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, b.id(file.edition), b.libraries[file.library])
	}
	browse, items, stores := catalog.NewBrowseRepository(b.pool), catalog.NewItemRepository(b.pool), pgstore.NewPostgresProvider(b.pool)
	handler := handlers.NewItemsHandler(browse, items, catalog.NewEpisodeRepository(b.pool), catalog.NewSeasonRepository(b.pool), nil, scanner.NewFileRepository(b.pool), stores, b.details, nil)
	handler.SetEbookReaderProgressStore(handlers.NewPGEbookReaderProgressStore(b.pool))
	lists, pages := handlers.NewCatalogHandler(catalog.NewCatalogResolver(browse, items).WithUserStoreProvider(stores), handler), handlers.NewCatalogResourceHandler(handler)

	use := map[string]string{
		"recording": `INSERT INTO user_watch_progress (user_id, profile_id, media_item_id, position_seconds, duration_seconds, updated_at) VALUES ($1, 'reader', $2, 25, 100, now())`,
		"print": `INSERT INTO ebook_reader_progress (user_id, profile_id, content_id, file_id, location, progress, updated_at)
			SELECT $1, 'reader', content_id, MIN(id), '', 0.25, now() FROM media_files WHERE content_id = $2 GROUP BY content_id`,
	}
	const both, recording, small, large = "[audiobook ebook]", "recording audiobook 100s 0p", "print ebook 0s 100p", "print ebook 0s 300p"
	for _, tc := range []struct {
		used, library string
		scoped        bool
		want          string // the formats and the edition
		minutes       string // what a list sorted by length names
	}{
		{"", "", false, both + " " + recording, "2"},
		{"", "open", false, both + " " + recording, "2"},
		{"", "closed", false, both + " " + recording, ""},
		{"", "open", true, both + " " + recording, "2"},
		{"", "closed", true, "[ebook] " + large, ""},
		{"print", "", false, both + " " + large, "2"},
		{"print", "closed", false, both + " " + large, ""},
		{"print", "open", true, both + " " + small, "2"},
		{"recording", "open", true, both + " " + recording, "2"},
		{"recording", "closed", true, "[ebook] " + large, ""},
		{"recording", "closed", false, both + " " + recording, ""},
	} {
		if tc.used != "" {
			b.exec(use[tc.used], b.userID, b.id(tc.used))
		}
		viewer := handlers.ItemViewer{UserID: b.userID, ProfileID: "reader", Access: b.viewer(func(f *catalog.AccessFilter) {
			f.AllowedLibraryIDs, f.ScopeFilesToLibrary = []int{b.libraries["open"], b.libraries["closed"]}, tc.scoped
		})}
		request := catalog.CatalogRequest{Source: catalog.CatalogSourceQuery, CursorPaging: true, Limit: 20, Query: catalog.QueryDefinition{MediaScope: "book", Sort: catalog.QuerySort{Field: "runtime", Order: "desc"}}}
		inLibrary := viewer
		if tc.library != "" {
			library := b.libraries[tc.library]
			inLibrary.Access.PresentationLibraryID, request.Query.LibraryIDs = &library, []int{library}
		}
		when := fmt.Sprintf("used %q, library %q, scoped %t", tc.used, tc.library, tc.scoped)
		describe := func(formats []string, id, format string, seconds, pages int) string {
			return fmt.Sprintf("%v %s %s %ds %dp", formats, strings.TrimPrefix(id, b.tag+"-"), format, seconds, pages)
		}

		detail, err := pages.ItemDetail(t.Context(), inLibrary, b.id("book"))
		if err != nil {
			t.Fatal(err)
		}
		var formats, files []string
		for _, edition := range detail.Book.Editions {
			formats = append(formats, edition.Format)
			for _, file := range edition.Versions {
				files = append(files, fmt.Sprint(file.LibraryID))
			}
		}
		of := detail.Book.Described
		if got := describe(formats, detail.PlayContentID, of.Format, of.DurationSeconds, of.PageCount); got != tc.want {
			t.Errorf("%s: the page says %s, want %s", when, got, tc.want)
		}
		if of.ContentID != detail.PlayContentID || detail.Book.PlayContentIDs[of.Format] != detail.PlayContentID || slices.Contains(files, fmt.Sprint(b.libraries["forbidden"])) {
			t.Errorf("%s: the page opens %s, describes %s, its buttons open %v, files in libraries %v", when, detail.PlayContentID, of.ContentID, detail.Book.PlayContentIDs, files)
		}
		batch, err := pages.ItemCardsBatch(t.Context(), inLibrary, []string{b.id("book")})
		if err != nil || len(batch.Items) != 1 {
			t.Fatal(batch, err)
		}
		card := batch.Items[0].Book
		if got := describe(card.Formats, batch.Items[0].Detail.PlayContentID, card.Format, card.DurationSeconds, card.PageCount); got != tc.want {
			t.Errorf("%s: the batch says %s, want %s", when, got, tc.want)
		}
		list, err := lists.Browse(t.Context(), viewer, request)
		if err != nil {
			t.Fatal(err)
		}
		for _, item := range list.Items {
			if item.ContentID != b.id("book") {
				continue
			}
			if got := describe(item.Book.Formats, item.PlayContentID, item.Book.Format, item.Book.DurationSeconds, item.Book.PageCount); got != tc.want {
				t.Errorf("%s: the list says %s, want %s", when, got, tc.want)
			}
			want := "null"
			if tc.minutes != "" {
				want = `{"runtime_minutes":` + tc.minutes + `}`
			}
			if metrics, _ := json.Marshal(item.SortMetrics); string(metrics) != want {
				t.Errorf("%s: the list is sorted by %s, want %s", when, metrics, want)
			}
		}
		if !slices.ContainsFunc(list.Items, func(item handlers.CollectionItemView) bool { return item.ContentID == b.id("book") }) {
			t.Errorf("%s: the list leaves the book out", when)
		}
		b.exec(`DELETE FROM user_watch_progress WHERE user_id = $1`, b.userID)
		b.exec(`DELETE FROM ebook_reader_progress WHERE user_id = $1`, b.userID)
	}
}

// A long series shows the books around the one whose page it is.
func TestSeriesRowHoldsItsBookDB(t *testing.T) {
	b := newBookTable(t)
	b.exec(`INSERT INTO media_items (content_id, type, title, sort_title, status) SELECT $1 || '-' || lpad(i::text, 2, '0'), 'ebook', 'Title', 'Title', '' FROM generate_series(1, 40) i`, b.tag)
	b.exec(`INSERT INTO media_item_libraries (content_id, media_folder_id) SELECT content_id, $2 FROM media_items WHERE content_id LIKE $1 || '-%'`, b.tag, b.libraries["open"])
	b.exec(`INSERT INTO ebook_series (content_id, series_name, series_index) SELECT content_id, $1, right(content_id, 2)::int FROM media_items WHERE content_id LIKE $1 || '-%'`, b.tag)
	for page, want := range map[string]string{"01": "01-30", "15": "01-30", "20": "06-35", "40": "11-40"} {
		detail, err := b.details.GetItemDetail(t.Context(), b.id(page), b.viewer(nil))
		if err != nil {
			t.Fatal(err)
		}
		entries := detail.Ebook.Series.Entries
		has := slices.ContainsFunc(entries, func(entry catalog.AudiobookRelatedItem) bool { return entry.ContentID == b.id(page) })
		if got := entries[0].ContentID + entries[len(entries)-1].ContentID; !has || len(entries) != 30 || strings.ReplaceAll(got, b.tag, "") != "-"+want {
			t.Errorf("the series on the page of book %s has %d books from %s, itself among them: %t, want %s", page, len(entries), got, has, want)
		}
	}
}

// The value a card names beside a sorted list is of what the card shows, though the
// list is in the order of the book's own.
func TestSortedCardsNameWhatTheyShowDB(t *testing.T) {
	b := newBookTable(t)
	b.addBooks()
	b.exec(`UPDATE people SET name = 'a secret narrator' || $1 WHERE name = 'secret narrator' || $1`, b.tag)
	b.exec(`UPDATE media_items SET release_date = make_date(year, 1, 2) WHERE content_id LIKE $1 || '%'`, b.tag)
	b.refresh("print")
	browse, items := catalog.NewBrowseRepository(b.pool), catalog.NewItemRepository(b.pool)
	stores := pgstore.NewPostgresProvider(b.pool)
	lists := handlers.NewCatalogHandler(catalog.NewCatalogResolver(browse, items).WithUserStoreProvider(stores), handlers.NewItemsHandler(browse, items, catalog.NewEpisodeRepository(b.pool),
		catalog.NewSeasonRepository(b.pool), nil, scanner.NewFileRepository(b.pool), stores, b.details, nil))
	b.exec(`UPDATE media_files SET bitrate = CASE content_id WHEN $1 THEN 320 ELSE 64 END, duration = CASE content_id WHEN $1 THEN 36000 ELSE 18000 END
		WHERE content_id IN ($1, $2)`, b.id("secret"), b.id("second"))
	b.exec(`INSERT INTO user_watch_progress (user_id, profile_id, media_item_id, position_seconds, duration_seconds, updated_at) VALUES
		($1, 'reader', $2, 25, 100, now() - interval '1 hour'), ($1, 'reader', $3, 50, 100, now())`, b.userID, b.id("second"), b.id("secret"))
	told := func(viewer, scope, field string) string {
		t.Helper()
		filter := b.viewer(nil)
		if viewer == "limited" {
			filter = b.hidingRecording()["rating"]
		}
		page, err := lists.Browse(t.Context(), handlers.ItemViewer{UserID: b.userID, ProfileID: "reader", Access: filter}, catalog.CatalogRequest{Source: catalog.CatalogSourceQuery, CursorPaging: true, Limit: 20,
			Query: catalog.QueryDefinition{MediaScope: scope, LibraryIDs: []int{b.libraries["open"], b.libraries["closed"]}, Sort: catalog.QuerySort{Field: field, Order: "asc"}}})
		if err != nil {
			t.Fatal(err)
		}
		for _, item := range page.Items {
			if item.ContentID == b.id("book") {
				metrics, _ := json.Marshal(item.SortMetrics)
				return strings.ReplaceAll(string(metrics), b.tag, "")
			}
		}
		return "no such book"
	}
	for viewer, want := range map[string]map[string]string{
		"anyone": {"author": `{"author":"secret author"}`, "narrator": `{"narrator":"a secret narrator"}`, "series": `{"series_name":"secret saga"}`, "release_date": `{"release_date":"1902-01-02"}`,
			"runtime": `{"runtime_minutes":600}`, "bitrate": `{"bitrate_kbps":320}`, "progress": `{"progress_ratio":0.5}`, "plays": `null`, "date_viewed": `null`},
		"limited": {"author": `{"author":"print author"}`, "narrator": `{"narrator":"second narrator"}`, "series": `{"series_name":"saga"}`, "release_date": `{"release_date":"1901-01-02"}`,
			"runtime": `{"runtime_minutes":300}`, "bitrate": `{"bitrate_kbps":64}`, "progress": `{"progress_ratio":0.25}`, "plays": `null`, "date_viewed": `null`},
	} {
		for field, metrics := range want {
			if got := told(viewer, "book", field); got != metrics {
				t.Errorf("%s, sorted by %s: the card of the book tells %s, want %s", viewer, field, got, metrics)
			}
		}
	}

	for _, field := range []string{"runtime", "bitrate"} {
		if got := told("anyone", "ebook", field); got != "null" {
			t.Errorf("among ebooks, sorted by %s: the card tells %s of a recording", field, got)
		}
	}

	// What the profile finished counts for the book, in a hidden edition too.
	b.exec(`INSERT INTO user_watch_history (id, user_id, profile_id, media_item_id, watched_at, completed) VALUES
		('1', $1, 'reader', $2, '2026-01-02T03:04:05Z', true), ('2', $1, 'reader', $2, '2026-02-03T04:05:06Z', true), ('3', $1, 'reader', $3, '2026-01-01T00:00:00Z', true)`, b.userID, b.id("secret"), b.id("second"))
	b.exec(`UPDATE user_watch_progress SET completed = true, updated_at = '2026-01-01' WHERE user_id = $1 AND media_item_id = $2`, b.userID, b.id("second"))
	for field, want := range map[string]string{"plays": `{"play_count":3}`, "date_viewed": `{"viewed_at":"2026-02-03T04:05:06Z"}`, "progress": `null`} {
		if got := told("limited", "book", field); got != want {
			t.Errorf("a finished book, sorted by %s, tells %s, want %s", field, got, want)
		}
	}

	// A page read before the viewer's access changed can hold a book of which they
	// see no edition by now.
	none := b.viewer(func(f *catalog.AccessFilter) { f.MaxAdvisoryAge = 1 })
	stored, err := items.GetByIDs(t.Context(), []string{b.id("book")})
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"author", "narrator", "series"} {
		if names, err := catalog.ListSortNames(t.Context(), b.pool, b.details.ShowBooksTo(t.Context(), stored, none), field, none); err != nil || len(names) != 0 {
			t.Errorf("a book without a visible edition names its %s: %v, %v", field, names, err)
		}
	}
}

// An edition can have files in several libraries. Rules, sorts and facets read
// those that its page offers the viewer.
func TestRulesReadTheFilesOfAPageDB(t *testing.T) {
	b := newBookTable(t)
	b.add("in two libraries", tableEdition{name: "recording", kind: "audiobook", library: "open", age: 8})
	b.add("in one", tableEdition{name: "other", kind: "audiobook", library: "open", age: 8})
	file := func(edition, library, language string, bitrate int) {
		b.exec(`DELETE FROM media_files WHERE content_id = $1 AND media_folder_id = $2`, b.id(edition), b.libraries[library])
		b.exec(`INSERT INTO media_files (content_id, media_folder_id, file_path, bitrate, audio_tracks) VALUES ($1, $2, $1 || $3, $4, jsonb_build_array(jsonb_build_object('language', $3::text)))`,
			b.id(edition), b.libraries[library], language, bitrate)
	}
	file("recording", "open", "en", 64)
	file("recording", "closed", "de", 320)
	b.exec(`INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, b.id("recording"), b.libraries["closed"])
	file("other", "open", "en", 128)
	tells := func(filter catalog.AccessFilter) string {
		t.Helper()
		resolver := catalog.NewCatalogResolver(catalog.NewBrowseRepository(b.pool), catalog.NewItemRepository(b.pool)) // It keeps facets for a while.
		req := catalog.CatalogRequest{Source: catalog.CatalogSourceQuery, CursorPaging: true, Limit: 100,
			Query: catalog.QueryDefinition{MediaScope: "book", Sort: catalog.QuerySort{Field: "bitrate", Order: "desc"}}}
		facets, err := resolver.ListFiltersWithOptions(t.Context(), req, filter, catalog.CatalogFilterOptions{IncludeTechnical: true})
		if err != nil {
			t.Fatal(err)
		}
		ranked, err := resolver.Resolve(t.Context(), req, filter)
		if err != nil || len(ranked.Items) != 2 {
			t.Fatalf("%+v, %v", ranked, err)
		}
		req.Query.Groups = []catalog.QueryGroup{{Match: "all", Rules: []catalog.QueryRule{{Field: "audio_language", Op: "is", Value: "de"}}}}
		found, err := resolver.Resolve(t.Context(), req, filter)
		if err != nil {
			t.Fatal(err)
		}
		return fmt.Sprintf("languages %v, highest bitrate %s, %d in German", facets.AudioLanguages, strings.TrimPrefix(ranked.Items[0].ContentID, b.tag+"-"), found.Total)
	}
	const all, open = "languages [de en], highest bitrate in two libraries, 1 in German", "languages [en], highest bitrate in one, 0 in German"
	if got := tells(b.viewer(nil)); got != all {
		t.Errorf("without limits: %s, want %s", got, all)
	}
	for _, limit := range []string{"allowed library", "disabled library"} {
		filter := b.hidingRecording()[limit]
		if limit == "disabled library" {
			// Otherwise the edition itself is hidden.
			b.exec(`DELETE FROM media_item_libraries WHERE content_id = $1 AND media_folder_id = $2`, b.id("recording"), b.libraries["closed"])
		}
		if got := tells(filter); got != open {
			t.Errorf("limited by %s: %s, want %s", limit, got, open)
		}
	}
	if _, err := catalog.NewFolderRepository(b.pool).Update(t.Context(), b.libraries["closed"], catalog.UpdateFolderInput{BookFormats: &[]string{"ebook"}}); err != nil {
		t.Fatal(err)
	}
	if got := tells(b.viewer(nil)); got != open {
		t.Errorf("with audiobooks switched off in the other library: %s, want %s", got, open)
	}
}

// Beside a book, one whose text is another edition's has that edition's place in
// the series, and is not there when that edition is not. What the profile finished in a hidden edition is finished,
// and what it only started there is not told.
func TestBooksBesideABookOfHiddenEditionsDB(t *testing.T) {
	b := newBookTable(t)
	b.add("companion", tableEdition{name: "companion print", kind: "ebook", library: "open", author: "writer", series: "Shelf", index: 1, age: 8})
	b.add("two places", tableEdition{name: "hidden place", kind: "audiobook", library: "open", author: "writer", series: "Shelf", index: 107, age: 17, matched: true},
		tableEdition{name: "shown place", kind: "ebook", library: "open", author: "writer", series: "shelf", index: 5, age: 8})
	b.add("elsewhere", tableEdition{name: "hidden there", kind: "audiobook", library: "open", author: "writer", series: "Shelf", index: 108, age: 17, matched: true},
		tableEdition{name: "shown elsewhere", kind: "ebook", library: "open", author: "writer", series: "another", index: 3, age: 8})
	b.exec(`INSERT INTO user_watch_progress (user_id, profile_id, media_item_id, position_seconds, duration_seconds, completed) VALUES
		($1, 'reader', $2, 100, 100, true), ($1, 'reader', $3, 50, 100, false)`, b.userID, b.id("hidden place"), b.id("hidden there"))
	for viewer, want := range map[string]struct{ row, tab string }{
		"anyone":  {"companion 1, two places 107 finished, elsewhere 108 at 0.5", "3 books, 1 finished, 1 started"},
		"limited": {"companion 1, two places 5 finished", "3 books, 1 finished, 0 started"},
	} {
		filter := b.viewer(nil)
		if viewer == "limited" {
			filter = b.hidingRecording()["rating"]
		}
		detail, err := b.details.GetItemDetail(t.Context(), b.id("companion"), filter)
		if err != nil {
			t.Fatal(err)
		}
		var row []string
		for _, entry := range detail.Book.Series.Entries {
			told := strings.TrimPrefix(entry.ContentID, b.tag+"-")
			if entry.SeriesIndex != nil {
				told += fmt.Sprintf(" %d", *entry.SeriesIndex)
			}
			if entry.Played {
				told += " finished"
			}
			if entry.ProgressRatio != nil {
				told += fmt.Sprintf(" at %v", *entry.ProgressRatio)
			}
			row = append(row, told)
		}
		if got := strings.Join(row, ", "); got != want.row {
			t.Errorf("%s: the series is %s, want %s", viewer, got, want.row)
		}
		groups, err := catalog.ListAudiobookGroups(t.Context(), b.pool, catalog.AudiobookGroupsQuery{LibraryID: b.libraries["open"], GroupBy: catalog.AudiobookGroupByAuthor, CursorPaging: true}, filter)
		if err != nil || len(groups.Groups) != 1 {
			t.Fatalf("%+v, %v", groups, err)
		}
		writer := groups.Groups[0]
		if got := fmt.Sprintf("%d books, %d finished, %d started", writer.ItemCount, writer.FinishedCount, writer.InProgressCount); got != want.tab {
			t.Errorf("%s: the author's group has %s, want %s", viewer, got, want.tab)
		}
	}
}

// The rows of a book's page, the tabs of its library and Next in series show
// each book once, as the book, on the page of an edition too. Finishing the ebook
// finishes the book. A tab for one format has the books with an edition in it.
func TestBooksBesideABookDB(t *testing.T) {
	b := newBookTable(t)
	b.addBooks()
	b.add("read since", tableEdition{name: "read recording", kind: "audiobook", library: "open", author: "print author", age: 8})
	b.add("more alike", tableEdition{name: "more alike print", kind: "ebook", library: "open", author: "other author", genres: []string{b.tag + " other genre", b.tag + " print genre"}, age: 8})
	b.exec(`INSERT INTO ebook_reader_progress (user_id, profile_id, content_id, file_id, location, progress)
		SELECT $1, 'reader', content_id, id, '', 1 FROM media_files WHERE content_id = $2`, b.userID, b.id("prequel"))
	limited := b.hidingRecording()["rating"]

	row := func(items []catalog.AudiobookRelatedItem) string {
		var names []string
		for _, item := range items {
			name := strings.TrimPrefix(item.ContentID, b.tag+"-")
			if item.Played {
				name += " (played)"
			}
			names = append(names, name)
		}
		return strings.Join(names, ", ")
	}
	for _, page := range []string{"book", "print"} {
		detail, err := b.details.GetItemDetail(t.Context(), b.id(page), limited)
		if err != nil {
			t.Fatal(err)
		}
		series, related := (*catalog.AudiobookSeriesGroup)(nil), catalog.AudiobookRelatedContent{}
		if detail.Book != nil {
			series, related = detail.Book.Series, detail.Book.Related
		} else {
			series, related = detail.Ebook.Series, detail.Ebook.Related
			if detail.WorkID != b.id("book") {
				t.Errorf("the ebook belongs to the book %q", detail.WorkID)
			}
		}
		// The series of the book is stored as the hidden edition's. Its page still
		// has the book in this one.
		if series == nil || row(series.Entries) != "first of saga (played), book, third of saga" {
			t.Errorf("%s: series row %+v", page, series)
		}
		if got := row(related.AlsoByAuthor); got != "read since, first of saga (played)" {
			t.Errorf("%s: also by the author: %s", page, got)
		}
		if got := row(related.Similar); got != "more alike, alike" {
			t.Errorf("%s: similar: %s", page, got)
		}
	}

	// Someone who wrote only ebooks is found among the authors of books.
	for scope, want := range map[string]int{"book": 1, "ebook": 1, "audiobook": 0} {
		found, err := catalog.NewPersonRepository(b.pool).SearchScoped(t.Context(), "other author"+b.tag, 20, scope, limited)
		if err != nil || len(found) != want {
			t.Errorf("people search in the scope %s finds %d, %v, want %d", scope, len(found), err, want)
		}
	}

	groups := func(t *testing.T, by catalog.AudiobookGroupBy, format string) string {
		t.Helper()
		result, err := catalog.ListAudiobookGroups(t.Context(), b.pool, catalog.AudiobookGroupsQuery{LibraryID: b.libraries["open"], GroupBy: by, Format: format, CursorPaging: true}, b.viewer(nil))
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, group := range result.Groups {
			names = append(names, fmt.Sprintf("%s %d books %d s %d finished", strings.TrimSuffix(group.Name, b.tag), group.ItemCount, group.TotalDurationSeconds, group.FinishedCount))
		}
		return strings.Join(names, ", ")
	}
	check := func(t *testing.T) {
		if got, want := groups(t, catalog.AudiobookGroupByAuthor, ""), "other author 2 books 0 s 0 finished, print author 2 books 200 s 1 finished, "+
			"secret author 1 books 100 s 0 finished, shared author 2 books 100 s 0 finished, third author 1 books 100 s 0 finished"; got != want {
			t.Errorf("authors: %s\nwant %s", got, want)
		}
		if got, want := groups(t, catalog.AudiobookGroupBySeries, ""), "Saga 2 books 200 s 1 finished, secret saga 1 books 100 s 0 finished"; got != want {
			t.Errorf("series: %s\nwant %s", got, want)
		}
		if got, want := groups(t, catalog.AudiobookGroupByAuthor, "audiobook"), "print author 2 books 200 s 1 finished, "+
			"secret author 1 books 100 s 0 finished, shared author 1 books 100 s 0 finished, third author 1 books 100 s 0 finished"; got != want {
			t.Errorf("authors of audiobooks: %s\nwant %s", got, want)
		}
		if got, want := groups(t, catalog.AudiobookGroupByAuthor, "ebook"), "other author 2 books 0 s 0 finished, print author 1 books 100 s 1 finished, "+
			"secret author 1 books 100 s 0 finished, shared author 2 books 100 s 0 finished, third author 1 books 100 s 0 finished"; got != want {
			t.Errorf("authors of ebooks: %s\nwant %s", got, want)
		}
	}
	t.Run("tabs, live", check)
	if _, err := catalog.RefreshAudiobookGroupStats(t.Context(), b.pool, 0); err != nil {
		t.Fatal(err)
	}
	t.Run("tabs, precomputed", check)
}

// countedProbes stands in for the repair of files and counts those it is given.
type countedProbes struct{ files []string }

func (p *countedProbes) EnsureProbeOnly(_ context.Context, file *models.MediaFile) (*models.MediaFile, error) {
	p.files = append(p.files, file.ContentID)
	return file, nil
}

func (p *countedProbes) EnsureCopySafetyCached(ctx context.Context, file *models.MediaFile) (*models.MediaFile, error) {
	return p.EnsureProbeOnly(ctx, file)
}

// The page of a book reads no audio file for the tracks that it does not show, only
// for a recording whose length is unknown.
func TestBookPageProbesOnlyWhatItShowsDB(t *testing.T) {
	b := newBookTable(t)
	b.add("book", tableEdition{name: "known", kind: "audiobook", library: "open"}, tableEdition{name: "unknown", kind: "audiobook", library: "open"})
	b.exec(`UPDATE media_files SET base_type = 'audiobook', container = 'mp3', codec_audio = 'mp3', probe_source = 'local', probe_updated_at = now(), chapters = '[]' WHERE content_id LIKE $1 || '%'`, b.tag)
	b.exec(`UPDATE media_files SET duration = 0 WHERE content_id = $1`, b.id("unknown"))
	var probes countedProbes
	b.details.SetProbeEnsurer(&probes)
	if detail, err := b.details.GetItemDetail(t.Context(), b.id("book"), b.viewer(nil)); err != nil || len(detail.Book.Editions) != 2 {
		t.Fatalf("%+v, %v", detail, err)
	}
	if !slices.Equal(probes.files, []string{b.id("unknown")}) {
		t.Errorf("the page had %q probed, want only the recording of unknown length", probes.files)
	}
}

func TestPlayEdition(t *testing.T) {
	now := time.Now()
	for name, tc := range map[string]struct {
		editions []string // an ID that starts with "e" is an ebook's
		shown    string
		lastUse  map[string]time.Time
		want     string
	}{
		"the one used last":                    {[]string{"a", "b", "c"}, "a", map[string]time.Time{"b": now.Add(-time.Hour), "c": now}, "c"},
		"used last, but it has no file":        {[]string{"a", "b"}, "a", map[string]time.Time{"b": now.Add(-time.Hour), "gone": now}, "b"},
		"used at a time that was not recorded": {[]string{"a", "b"}, "a", map[string]time.Time{"b": {}}, "b"},
		"never used: the one the book shows":   {[]string{"a", "b"}, "b", nil, "b"},
		"never used, and that one has no file": {[]string{"a", "b"}, "gone", nil, "a"},
		"none has a file":                      {nil, "a", map[string]time.Time{"a": now}, ""},
		"never used: listening before reading": {[]string{"e", "a"}, "e", nil, "a"},
		"never used, and no audiobook":         {[]string{"e", "e2"}, "e2", nil, "e2"},
		"read last":                            {[]string{"e", "a"}, "a", map[string]time.Time{"e": now}, "e"},
	} {
		var editions []catalog.BookEdition
		for _, id := range tc.editions {
			kind := "audiobook"
			if strings.HasPrefix(id, "e") {
				kind = "ebook"
			}
			editions = append(editions, catalog.BookEdition{ContentID: id, Type: kind})
		}
		if got := catalog.PlayEdition(editions, tc.shown, tc.lastUse); got != tc.want {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}
}
