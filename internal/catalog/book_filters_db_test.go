package catalog_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/ratingsources"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

// limitedViewer is a viewer with limits, and which editions they may see.
type limitedViewer struct {
	limit func(*bookWorld, *catalog.AccessFilter)
	sees  func(randomEdition) bool
}

func (v limitedViewer) with(other limitedViewer) limitedViewer {
	return limitedViewer{
		func(w *bookWorld, f *catalog.AccessFilter) { v.limit(w, f); other.limit(w, f) },
		func(e randomEdition) bool { return v.sees(e) && other.sees(e) },
	}
}

type randomEdition struct {
	name, kind, library              string
	adult, gory, matched, bare, gone bool
	title, sortTitle, original, plot string
	genres                           []string
	year, minute                     int
	authors, narrators               []string
	series                           string
	place                            int
}

type randomBook struct {
	name     string
	editions []randomEdition
	// chosen is the edition an admin chose, "" for none.
	chosen string
	// locks are the fields an admin locked on the book, with the values of written.
	locks   []int
	written randomEdition
}

// bookWorld is a shelf of books in libraries of its own. The filter is that of the
// viewer who reads it.
type bookWorld struct {
	name, tag string
	libraries map[string]int
	filter    catalog.AccessFilter
	index     catalog.CatalogSearchProvider
}

func (w *bookWorld) id(name string) string { return w.tag + "-" + name }

// question is what one round asks of both worlds.
type question struct {
	def     catalog.QueryDefinition
	library string
	prefix  string
	search  string
	// operators is a search with a quoted phrase, an exclusion or both.
	operators string
	person    string
	// books are those whose pages are opened, some at an edition, or that a profile finished.
	books   []string
	groupBy catalog.AudiobookGroupBy
	// surfaces are the ones to ask, by the order of their names. All of them for every
	// question would take a minute.
	surfaces []int
}

// What a limited viewer finds, counts and is offered as a filter is what they would if
// the editions they may not see did not exist: in every list, total, facet, letter, tab
// and search, and in the rows that start from a book. For each viewer a second world has the same books without those editions,
// for a viewer without limits.
//
// It takes about twenty seconds: it asks both worlds many random questions.
func TestLimitedViewerFindsBooksAsIfHiddenEditionsDidNotExistDB(t *testing.T) {
	b := newBookTable(t)
	catalog.SetFewBooks(10, 20, t.Cleanup)
	random := rand.New(rand.NewPCG(20, 26))
	shelf := randomBooks(random, shelfSize)

	rating := limitedViewer{func(_ *bookWorld, f *catalog.AccessFilter) { f.MaxContentRating = "PG-13" }, func(e randomEdition) bool { return !e.adult }}
	tagged := limitedViewer{func(_ *bookWorld, f *catalog.AccessFilter) { f.MaturityLimits = f.WithExcludedTags([]string{"gore"}) }, func(e randomEdition) bool { return !e.gory }}
	allowed := limitedViewer{func(w *bookWorld, f *catalog.AccessFilter) { f.AllowedLibraryIDs = []int{w.libraries["open"]} }, func(e randomEdition) bool { return e.library == "open" }}
	disabled := limitedViewer{func(w *bookWorld, f *catalog.AccessFilter) { f.DisabledLibraryIDs = []int{w.libraries["closed"]} }, func(e randomEdition) bool { return e.library == "open" }}
	silent := limitedViewer{func(_ *bookWorld, f *catalog.AccessFilter) { f.ExcludedMediaTypes = []string{"audiobook"} }, func(e randomEdition) bool { return e.kind != "audiobook" }}

	limited := b.world("whole", shelf, nil)
	finds := b.finds()
	surfaces := slices.Sorted(maps.Keys(finds))
	questions := make([]question, 2*len(surfaces))
	for i := range questions {
		questions[i] = randomQuestion(random)
		// Each surface is asked by a fifth of them.
		for j := i; j < i+len(surfaces); j += 5 {
			questions[i].surfaces = append(questions[i].surfaces, j%len(surfaces))
		}
	}
	for name, viewer := range map[string]limitedViewer{
		"rating": rating, "allowed library": allowed, "tag and library": tagged.with(disabled), "no audiobooks": silent,
	} {
		t.Run(name, func(t *testing.T) {
			setup := b.t
			b.t = t
			free := b.world("free", shelf, viewer.sees)
			hiding := *limited
			hiding.filter = catalog.AccessFilter{}
			viewer.limit(&hiding, &hiding.filter)
			for world, profile := range map[*bookWorld]string{&hiding: name + " limited", free: name + " free"} {
				world.filter.UserID, world.filter.ProfileID = b.userID, profile
				b.uses(world, shelf, viewer.sees)
			}
			b.t = setup
			t.Parallel()
			failures := 0
			for _, q := range questions {
				for _, i := range q.surfaces {
					surface := surfaces[i]
					var answers [2]string
					for i, world := range []*bookWorld{&hiding, free} {
						found, err := finds[surface](t.Context(), world, q)
						if err != nil {
							t.Fatalf("%s of the %s world, asked %+v: %v", surface, world.name, q, err)
						}
						answer, err := json.Marshal(found)
						if err != nil {
							t.Fatal(err)
						}
						answers[i] = strings.NewReplacer(world.tag+"-", "", " "+world.tag, "", "null", "[]").Replace(string(answer))
					}
					if answers[0] != answers[1] {
						t.Errorf("limited by %s, %s, asked %+v:\nshows %s\nwants %s", name, surface, q, answers[0], answers[1])
						failures++
					}
				}
				if failures > 5 {
					t.FailNow()
				}
			}
		})
	}
	// Autovacuum can have counted the tables while they were empty, and a search then takes
	// seconds. The viewers above wait until this function ends.
	b.exec(`ANALYZE media_items, media_item_libraries, book_editions, book_works, item_people, people`)
}

// shelfSize is how many books a world has.
const shelfSize = 40

var (
	bookWords     = []string{"Amber", "Birch", "Cedar", "Dune", "Ébène", "7 Keys"}
	bookGenres    = []string{"Fantasy", "Horror", "Poetry"}
	bookAuthors   = []string{"Ada", "Bo", "Cy"}
	bookNarrators = []string{"Bo", "Nan", "Oz"}
	bookSeries    = []string{"Atlas", "Bestiary", ""}
)

func randomBooks(random *rand.Rand, n int) []randomBook {
	one := func(of []string) string { return of[random.IntN(len(of))] }
	some := func(of []string) []string {
		var picked []string
		for _, value := range of {
			if random.IntN(3) == 0 {
				picked = append(picked, value)
			}
		}
		return picked
	}
	text := func() randomEdition {
		first, second := one(bookWords), one(bookWords)
		e := randomEdition{
			title: first + " " + second, original: one(bookWords), plot: "Of " + one(bookWords) + " and " + one(bookWords),
			genres: some(bookGenres), year: 1975 + random.IntN(40), authors: some(bookAuthors), series: one(bookSeries), place: random.IntN(30),
		}
		if random.IntN(2) == 0 {
			e.sortTitle = second + ", " + first // A search engine has it of one edition alone.
		}
		return e
	}
	books := make([]randomBook, n)
	for i := range books {
		book := randomBook{name: fmt.Sprintf("book%02d", i), written: text()}
		book.written.narrators = some(bookNarrators)
		for j := range 1 + random.IntN(3) {
			e := text()
			e.name, e.minute = fmt.Sprintf("%s-edition%d", book.name, j), random.IntN(5)
			e.kind, e.library = one([]string{"audiobook", "ebook"}), one([]string{"open", "open", "closed", "closed", ""})
			e.adult, e.gory, e.matched, e.bare, e.gone = random.IntN(3) == 0, random.IntN(3) == 0, random.IntN(2) == 0, random.IntN(2) == 0, random.IntN(4) == 0
			if e.kind == "audiobook" {
				e.narrators = some(bookNarrators)
			}
			book.editions = append(book.editions, e)
			if random.IntN(6) == 0 {
				book.chosen = e.name
			}
		}
		// Name, overview, genres, cast, crew, release dates and series.
		for _, lock := range []int{0, 1, 2, 4, 5, 13, 18} {
			if random.IntN(8) == 0 {
				book.locks = append(book.locks, lock)
			}
		}
		books[i] = book
	}
	return books
}

func randomQuestion(random *rand.Rand) question {
	one := func(of []string) string { return of[random.IntN(len(of))] }
	word := func() string { return one(append([]string{"the", "e", "Am", "of"}, bookWords...)) }
	rule := func() catalog.QueryRule {
		is := one([]string{"is", "is_not"})
		switch random.IntN(11) {
		case 0, 1:
			return catalog.QueryRule{Field: "genre", Op: is, Value: one(bookGenres)}
		case 2:
			return catalog.QueryRule{Field: "title", Op: one([]string{"is", "is_not", "contains", "not_contains", "begins_with", "ends_with"}), Value: word()}
		case 3:
			return catalog.QueryRule{Field: "year", Op: one([]string{"gte", "lt", "is_not"}), Value: 1975 + random.IntN(40)}
		case 4:
			return catalog.QueryRule{Field: "decade", Op: is, Value: 1970 + 10*random.IntN(4)}
		case 5:
			return catalog.QueryRule{Field: "release_date", Op: one([]string{"gt", "lt"}), Value: fmt.Sprintf("%d-06-01", 1975+random.IntN(40))}
		case 6:
			return catalog.QueryRule{Field: "author", Op: is, Value: one(bookAuthors)}
		case 7:
			return catalog.QueryRule{Field: "narrator", Op: is, Value: one(bookNarrators)}
		case 8:
			return catalog.QueryRule{Field: "series", Op: is, Value: one(bookSeries[:2])}
		case 9:
			return catalog.QueryRule{Field: "type", Op: is, Value: one([]string{"audiobook", "ebook"})}
		default:
			return catalog.QueryRule{Field: "watched", Op: "is", Value: random.IntN(2) == 0}
		}
	}
	q := question{
		library: one([]string{"open", "closed", "", ""}), search: word(), person: one(append(bookAuthors, bookNarrators...)),
		groupBy: []catalog.AudiobookGroupBy{catalog.AudiobookGroupByAuthor, catalog.AudiobookGroupByNarrator, catalog.AudiobookGroupBySeries}[random.IntN(3)],
	}
	for range 6 {
		q.books = append(q.books, fmt.Sprintf("book%02d", random.IntN(shelfSize))+one([]string{"", "", "-edition0", "-edition1"}))
	}
	phrase := one([]string{one(bookWords) + " " + one(bookWords), "of " + one(bookWords), one(bookWords) + " and"})
	q.operators = fmt.Sprintf(one([]string{"%[1]q", "%[2]s -%[3]s", "%[2]s -%[1]q", "%[1]q -%[3]s"}), phrase, one(bookWords), one(bookWords))
	q.def = catalog.QueryDefinition{Match: one([]string{"all", "any"}), MediaScope: one([]string{"", "", "audiobook", "ebook"})}
	for range random.IntN(3) {
		group := catalog.QueryGroup{Match: one([]string{"all", "any"})}
		for range 1 + random.IntN(2) {
			group.Rules = append(group.Rules, rule())
		}
		q.def.Groups = append(q.def.Groups, group)
	}
	q.def.Sort = catalog.QuerySort{Field: one([]string{"title", "added_at", "release_date", "author", "narrator", "series"}), Order: one([]string{"asc", "desc"})}
	onlyEbooks := slices.ContainsFunc(q.def.Groups, func(group catalog.QueryGroup) bool {
		return slices.ContainsFunc(group.Rules, func(rule catalog.QueryRule) bool { return rule.Value == "ebook" })
	})
	if q.def.MediaScope == "ebook" || onlyEbooks { // They have no narrators to ask for.
		silent := func(field *string) { *field = strings.ReplaceAll(*field, "narrator", "author") }
		silent(&q.def.Sort.Field)
		for _, group := range q.def.Groups {
			for i := range group.Rules {
				silent(&group.Rules[i].Field)
			}
		}
	}
	if random.IntN(3) == 0 {
		q.prefix = one([]string{"a", "b", "c", "d", "é", "7", "#"})
	}
	return q
}

// world stores the shelf with the editions that sees admits, nil for all.
func (b *bookTable) world(name string, shelf []randomBook, sees func(randomEdition) bool) *bookWorld {
	b.t.Helper()
	b.worlds++
	w := &bookWorld{name: name, tag: fmt.Sprintf("%sw%d", b.tag, b.worlds), libraries: map[string]int{}}
	for _, library := range []string{"open", "closed"} {
		w.libraries[library] = b.number(`INSERT INTO media_folders (type, name, enabled) VALUES ('books', $1, true) RETURNING id`, w.tag+library)
	}
	for _, person := range slices.Compact(slices.Sorted(slices.Values(append(bookAuthors, bookNarrators...)))) {
		b.exec(`INSERT INTO people (id, name) SELECT COALESCE(MAX(id), 0) + 1, $1 FROM people`, person+" "+w.tag)
	}
	const credit = `INSERT INTO item_people (id, content_id, person_id, kind) SELECT COALESCE((SELECT MAX(id) FROM item_people), 0) + row_number() OVER (), $1, id, $2 FROM people WHERE name = ANY($3)`
	named := func(names []string) []string {
		tagged := make([]string, len(names))
		for i, name := range names {
			tagged[i] = name + " " + w.tag
		}
		return tagged
	}
	genres := func(e randomEdition) []string { return named(e.genres) }
	b.exec(`INSERT INTO library_collections (id, library_id, slug, title, collection_type) VALUES ($1, $2, $1, $1, 'manual')`, w.id("shelf"), w.libraries["open"])
	var books []string
	for _, book := range shelf {
		editions := book.editions
		if sees != nil {
			editions = slices.DeleteFunc(slices.Clone(editions), func(e randomEdition) bool { return !sees(e) })
		}
		if len(editions) == 0 {
			continue
		}
		id := w.id(book.name)
		books = append(books, id)
		b.exec(`INSERT INTO media_items (content_id, type, title) VALUES ($1, 'book', '')`, id)
		b.exec(`INSERT INTO book_works (work_content_id) VALUES ($1)`, id)
		b.exec(`INSERT INTO library_collection_items (collection_id, media_item_id) VALUES ($1, $2)`, w.id("shelf"), id)
		for _, e := range editions {
			edition, age, tags := w.id(e.name), 8, []string{}
			if e.adult {
				age = 17
			}
			if e.gory {
				tags = []string{"gore"}
			}
			b.exec(`INSERT INTO media_items (content_id, type, status, title, sort_title, original_title, overview, poster_path, genres, content_rating_age, custom_tags, year, release_date, created_at)
				VALUES ($1, $2, CASE WHEN $3 THEN 'matched' ELSE '' END, $4, $5, $6, $7, CASE WHEN $8 THEN '' ELSE 'cover' END, $9, $10, $11, $12, make_date($12, 6, 1), now() - interval '1 day' + $13 * interval '1 minute')`,
				edition, e.kind, e.matched, e.title, e.sortTitle, e.original, e.plot, e.bare, genres(e), age, tags, e.year, e.minute)
			b.exec(credit, edition, int(models.PersonKindAuthor), named(e.authors))
			b.exec(credit, edition, int(models.PersonKindNarrator), named(e.narrators))
			if e.series != "" {
				b.exec(`INSERT INTO `+e.kind+`_series (content_id, series_name, series_index) VALUES ($1, $2, NULLIF($3, 0))`, edition, e.series+" "+w.tag, e.place)
			}
			if e.library != "" {
				b.exec(`INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, edition, w.libraries[e.library])
				b.exec(`INSERT INTO media_files (content_id, media_folder_id, file_path, file_size, duration, missing_since) VALUES ($1, $2, '/' || $1, 1, 60, CASE WHEN $3 THEN now() END)`,
					edition, w.libraries[e.library], e.gone)
			}
			b.exec(`INSERT INTO book_editions (edition_content_id, work_content_id, link_source) VALUES ($1, $2, 'manual')`, edition, id)
			if e.library != "" {
				b.exec(`UPDATE media_item_libraries SET first_seen_at = now() WHERE content_id = $1`, edition) // Gives the book the library.
			}
			if e.name == book.chosen {
				b.exec(`UPDATE book_works SET chosen_edition_id = $2 WHERE work_content_id = $1`, id, edition)
			}
		}
		// bookworks passes by an edition in no library, so a book of such editions alone has
		// its text from before they left theirs.
		listed := slices.IndexFunc(editions, func(e randomEdition) bool { return e.library != "" })
		if listed < 0 {
			b.exec(`INSERT INTO media_item_libraries (content_id, media_folder_id) SELECT edition_content_id, $2 FROM book_editions WHERE work_content_id = $1`, id, w.libraries["open"])
		}
		if _, err := b.works.EnsureWork(context.Background(), w.id(editions[max(listed, 0)].name)); err != nil {
			b.t.Fatal(err)
		}
		if listed < 0 {
			b.exec(`DELETE FROM media_item_libraries WHERE content_id = $1 OR content_id IN (SELECT edition_content_id FROM book_editions WHERE work_content_id = $1)`, id)
		}
		locked := func(fields ...int) bool {
			return slices.ContainsFunc(fields, func(field int) bool { return slices.Contains(book.locks, field) })
		}
		b.exec(`UPDATE media_items SET locked_fields = $2,
				title = CASE WHEN 0 = ANY($2) THEN $3 ELSE title END, sort_title = CASE WHEN 0 = ANY($2) THEN $4 ELSE sort_title END,
				original_title = CASE WHEN 0 = ANY($2) THEN $5 ELSE original_title END, overview = CASE WHEN 1 = ANY($2) THEN $6 ELSE overview END,
				genres = CASE WHEN 2 = ANY($2) THEN $7 ELSE genres END,
				year = CASE WHEN 13 = ANY($2) THEN $8 ELSE year END, release_date = CASE WHEN 13 = ANY($2) THEN make_date($8, 6, 1) ELSE release_date END
			WHERE content_id = $1`,
			id, append([]int{}, book.locks...), book.written.title, book.written.sortTitle, book.written.original, book.written.plot, genres(book.written), book.written.year)
		if locked(4, 5) {
			b.exec(`DELETE FROM item_people WHERE content_id = $1`, id)
			b.exec(credit, id, int(models.PersonKindAuthor), named(book.written.authors))
			b.exec(credit, id, int(models.PersonKindNarrator), named(book.written.narrators))
		}
		if locked(18) {
			b.exec(`DELETE FROM book_series WHERE content_id = $1`, id)
			b.exec(`INSERT INTO book_series (content_id, series_name, series_index) SELECT $1, $2, NULLIF($3, 0) WHERE $4 <> ''`, id, book.written.series+" "+w.tag, book.written.place, book.written.series)
		}
	}
	w.index = catalog.SearchIndexOf(b.t, b.pool, w.tag, books)
	return w
}

// uses has the viewer of the world play an edition they may see of every third book, and
// like every book. For each book they have a profile that finished it alone.
func (b *bookTable) uses(w *bookWorld, shelf []randomBook, sees func(randomEdition) bool) {
	b.t.Helper()
	b.exec(`INSERT INTO user_profiles (id, user_id, name) VALUES ($1, $2, $1)`, w.filter.ProfileID, w.filter.UserID)
	b.exec(`INSERT INTO user_favorites (user_id, profile_id, media_item_id) SELECT $1, $2, media_item_id FROM library_collection_items WHERE collection_id = $3`,
		w.filter.UserID, w.filter.ProfileID, w.id("shelf"))
	for i, book := range shelf {
		at := slices.IndexFunc(book.editions, sees)
		if at < 0 {
			continue
		}
		b.exec(`INSERT INTO user_profiles (id, user_id, name) VALUES ($1, $2, $1)`, w.readerOf(book.name), w.filter.UserID)
		b.exec(`INSERT INTO user_watch_progress (user_id, profile_id, media_item_id, position_seconds, duration_seconds, completed) SELECT $1, $2, content_id, 60, 60, true FROM media_items WHERE content_id = $3 AND type = 'audiobook'`,
			w.filter.UserID, w.readerOf(book.name), w.id(book.editions[at].name))
		b.exec(`INSERT INTO ebook_reader_progress (user_id, profile_id, content_id, file_id, location, progress) SELECT $1, $2, mi.content_id, mf.id, '', 1 FROM media_items mi JOIN media_files mf USING (content_id) WHERE mi.content_id = $3 AND mi.type = 'ebook'`,
			w.filter.UserID, w.readerOf(book.name), w.id(book.editions[at].name))
		if i%3 != 0 {
			continue
		}
		b.exec(`INSERT INTO user_watch_history (id, user_id, profile_id, media_item_id, completed) VALUES ($3 || ' by ' || $2, $1, $2, $3, true)`,
			w.filter.UserID, w.filter.ProfileID, w.id(book.editions[at].name))
	}
}

func (w *bookWorld) readerOf(book string) string { return w.filter.ProfileID + " of " + book }

// finds is every way to find books by what they are called, are about or have for people.
func (b *bookTable) finds() map[string]func(context.Context, *bookWorld, question) (any, error) {
	resolver := catalog.NewCatalogResolver(catalog.NewBrowseRepository(b.pool), catalog.NewItemRepository(b.pool)).WithUserStoreProvider(pgstore.NewPostgresProvider(b.pool))
	people := catalog.NewPersonRepository(b.pool)
	// ask returns the books that every page of the request lists, sorted, and the total.
	ask := func(ctx context.Context, w *bookWorld, req catalog.CatalogRequest) (any, error) {
		req.Limit = 7
		var books []string
		total := 0
		for {
			page, err := resolver.Resolve(ctx, req, w.filter)
			if err != nil {
				return nil, err
			}
			if req.After == nil && req.Offset == 0 {
				total = page.Total
			}
			for _, item := range page.Items {
				books = append(books, item.ContentID)
			}
			switch {
			case !page.HasMore || len(page.Items) == 0:
				slices.Sort(books)
				return []any{books, total}, nil
			case req.CursorPaging:
				req.After = page.Next
			default:
				req.Offset += len(page.Items)
			}
		}
	}
	list := func(change func(*bookWorld, question, *catalog.CatalogRequest)) func(context.Context, *bookWorld, question) (any, error) {
		return func(ctx context.Context, w *bookWorld, q question) (any, error) {
			req := catalog.CatalogRequest{Source: catalog.CatalogSourceQuery, Query: w.def(q), NamePrefix: q.prefix, CursorPaging: true}
			change(w, q, &req)
			return ask(ctx, w, req)
		}
	}
	facets := func(change func(*bookWorld, question, *catalog.CatalogRequest)) func(context.Context, *bookWorld, question) (any, error) {
		return func(ctx context.Context, w *bookWorld, q question) (any, error) {
			req := catalog.CatalogRequest{Source: catalog.CatalogSourceQuery, Query: w.def(q), NamePrefix: q.prefix}
			change(w, q, &req)
			filters, err := resolver.ListFilters(ctx, req, w.filter)
			if err != nil {
				return nil, err
			}
			answers := []any{filters}
			for _, facet := range []string{"genre", "author", "narrator", "series"} {
				if facet == "narrator" && q.def.MediaScope == "ebook" {
					continue
				}
				for _, typed := range []string{"a", "b", "n"} {
					values, err := resolver.SearchFacet(ctx, req, w.filter, facet, typed, 10)
					if err != nil {
						return nil, err
					}
					answers = append(answers, values)
				}
			}
			return answers, nil
		}
	}
	shelf := func(w *bookWorld, _ question, req *catalog.CatalogRequest) {
		req.Source, req.CollectionID = catalog.CatalogSourceLibraryCollection, w.id("shelf")
	}
	favorites := func(_ *bookWorld, _ question, req *catalog.CatalogRequest) {
		req.Source = catalog.CatalogSourceFavorites
	}
	history := func(_ *bookWorld, _ question, req *catalog.CatalogRequest) { req.Source = catalog.CatalogSourceHistory }
	search := func(ctx context.Context, w *bookWorld, q question, query string) (any, error) {
		access := w.asked(q)
		if !access.Viewer.NarrowsCatalog() {
			access.Viewer.MaxAdvisoryAge = 99 // Hides nothing, and has the search read what a viewer with limits is shown.
			access.MaturityLimits = access.Viewer.MaturityLimits
		}
		found, err := w.index.Search(ctx, catalog.CatalogSearchRequest{Query: query, ItemTypes: catalog.MediaScopeItemTypes("book"), Access: access, CursorPaging: true, Limit: 100})
		if err != nil {
			return nil, err
		}
		var books []string
		for _, item := range found.Items {
			books = append(books, item.ContentID)
		}
		slices.Sort(books)
		return []any{books, found.Total, found.Provider}, nil
	}
	finds := map[string]func(context.Context, *bookWorld, question) (any, error){
		"index": func(ctx context.Context, w *bookWorld, q question) (any, error) {
			titled, err := search(ctx, w, q, q.search)
			if err != nil {
				return nil, err
			}
			credited, err := search(ctx, w, q, q.person+" "+w.tag)
			return []any{titled, credited}, err
		},
		"search with operators": func(ctx context.Context, w *bookWorld, q question) (any, error) {
			return search(ctx, w, q, q.operators)
		},
		"beside a book": eachBook(func(ctx context.Context, w *bookWorld, q question, book string) (any, error) {
			detail, err := b.details.GetItemDetail(ctx, w.id(book), w.filter)
			if errors.Is(err, catalog.ErrItemNotFound) {
				return nil, nil
			}
			if err != nil {
				return nil, err
			}
			var place []any
			var series *catalog.AudiobookSeriesGroup
			var related catalog.AudiobookRelatedContent
			switch {
			case detail.Book != nil:
				place, series, related = []any{detail.Book.SeriesName, detail.Book.SeriesIndex}, detail.Book.Series, detail.Book.Related
			case detail.Audiobook != nil:
				series, related = detail.Audiobook.Series, detail.Audiobook.Related
			default:
				series, related = detail.Ebook.Series, detail.Ebook.Related
			}
			if series != nil {
				for _, entry := range series.Entries {
					place = append(place, entry.SeriesPosition)
				}
			}
			return []any{place, series, related}, nil
		}),
		"next in series": eachBook(func(ctx context.Context, w *bookWorld, q question, book string) (any, error) {
			finished, _, _ := strings.Cut(book, "-")
			next, err := catalog.NewAudiobookNextRepository(b.pool).ListNextInSeries(ctx, catalog.NextInSeriesQuery{UserID: w.filter.UserID, ProfileID: w.readerOf(finished), Access: w.asked(q)})
			for i := range next {
				next[i].LastFinishedAt = time.Time{}
			}
			return next, err
		}),
		"list": list(func(*bookWorld, question, *catalog.CatalogRequest) {}),
		"search": list(func(_ *bookWorld, q question, req *catalog.CatalogRequest) {
			req.SearchQuery, req.Query.Sort = q.search, catalog.QuerySort{Field: "relevance"}
		}),
		"sorted search":          list(func(_ *bookWorld, q question, req *catalog.CatalogRequest) { req.SearchQuery = q.search }),
		"facets":                 facets(func(*bookWorld, question, *catalog.CatalogRequest) {}),
		"facets of a collection": facets(shelf),
		"facets of favorites":    facets(favorites),
		"facets of the history":  facets(history),
		"letters": func(ctx context.Context, w *bookWorld, q question) (any, error) {
			def := w.def(q)
			def.Sort = catalog.QuerySort{Field: "title", Order: "asc"}
			index, err := resolver.LetterIndex(ctx, catalog.CatalogRequest{Source: catalog.CatalogSourceQuery, Query: def}, w.filter)
			counts := map[string]int{}
			for _, letter := range index.Letters {
				counts[letter.Letter] = letter.Count
			}
			return counts, err
		},
		"tab": func(ctx context.Context, w *bookWorld, q question) (any, error) {
			library := q.library
			if library == "" {
				library = "open"
			}
			query := catalog.AudiobookGroupsQuery{LibraryID: w.libraries[library], GroupBy: q.groupBy, Format: q.def.MediaScope, IncludeTotal: true, CursorPaging: true, Limit: 2}
			var groups []any
			for {
				page, err := catalog.ListAudiobookGroups(ctx, b.pool, query, w.filter)
				if err != nil {
					return nil, err
				}
				for _, group := range page.Groups {
					// A stack of covers can miss some, since the group looks at eight of its books.
					groups = append(groups, []any{group.Name, group.ItemCount, group.FinishedCount, slices.Compact(group.PosterPaths), page.Total})
				}
				if query.After = page.Next; page.Next == nil {
					return groups, nil
				}
			}
		},
		"people": func(ctx context.Context, w *bookWorld, q question) (any, error) {
			found, err := people.SearchScoped(ctx, w.tag, 20, q.def.MediaScope, w.filter)
			names := make([]string, len(found))
			for i, person := range found {
				names[i] = person.Name
			}
			return slices.Compact(slices.Sorted(slices.Values(names))), err
		},
		"count of a smart collection": func(ctx context.Context, w *bookWorld, q question) (any, error) {
			def, err := json.Marshal(w.def(q))
			if err != nil {
				return nil, err
			}
			return catalog.CountPersonalCollections(ctx, b.pool, w.filter.UserID, []catalog.PersonalCollectionDefinition{{ID: "smart", CollectionType: "smart", QueryDefinition: string(def)}}, w.filter)
		},
		"row": func(ctx context.Context, w *bookWorld, q question) (any, error) {
			items, more, err := catalog.CustomRowItems(ctx, b.pool, ratingsources.Selection{}, w.def(q), w.filter, 100)
			var books []string
			for _, item := range items {
				books = append(books, item.ContentID)
			}
			slices.Sort(books)
			return []any{books, more}, err
		},
	}
	for name, cursors := range map[string]bool{"": true, " by offset": false} {
		finds["person"+name] = list(func(w *bookWorld, q question, req *catalog.CatalogRequest) {
			req.Source, req.CursorPaging = catalog.CatalogSourcePerson, cursors
			req.PersonID = int64(b.number(`SELECT id FROM people WHERE name = $1`, q.person+" "+w.tag))
		})
		finds["collection"+name] = list(func(w *bookWorld, q question, req *catalog.CatalogRequest) {
			shelf(w, q, req)
			req.SearchQuery, req.CursorPaging = q.search, cursors
		})
		finds["favorites"+name] = list(func(w *bookWorld, q question, req *catalog.CatalogRequest) {
			favorites(w, q, req)
			req.SearchQuery, req.CursorPaging = q.search, cursors
		})
		finds["history"+name] = list(func(w *bookWorld, q question, req *catalog.CatalogRequest) {
			history(w, q, req)
			req.SearchQuery, req.CursorPaging = q.search, cursors
		})
	}
	return finds
}

// eachBook asks for each of the books of a question.
func eachBook(ask func(context.Context, *bookWorld, question, string) (any, error)) func(context.Context, *bookWorld, question) (any, error) {
	return func(ctx context.Context, w *bookWorld, q question) (any, error) {
		var answers []any
		for _, book := range q.books {
			answer, err := ask(ctx, w, q, book)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", book, err)
			}
			answers = append(answers, book, answer)
		}
		return answers, nil
	}
}

// asks returns the libraries of the world that the question is about.
func (w *bookWorld) asks(q question) []int {
	if q.library != "" {
		return []int{w.libraries[q.library]}
	}
	return []int{w.libraries["open"], w.libraries["closed"]}
}

// asked is the viewer's access within those libraries.
func (w *bookWorld) asked(q question) catalog.AccessFilter {
	viewer := w.filter
	access := viewer
	access.Viewer = &viewer
	libraries, _ := viewer.LibraryScope(w.asks(q))
	access.AllowedLibraryIDs = append([]int{}, libraries...)
	return access
}

// def is the question's definition in the libraries, and with the people, genres and series,
// of the world.
func (w *bookWorld) def(q question) catalog.QueryDefinition {
	def := q.def
	def.LibraryIDs = w.asks(q)
	def.Groups = make([]catalog.QueryGroup, len(q.def.Groups))
	for i, group := range q.def.Groups {
		def.Groups[i] = catalog.QueryGroup{Match: group.Match, Rules: slices.Clone(group.Rules)}
		for j, rule := range group.Rules {
			if slices.Contains([]string{"author", "narrator", "genre", "series"}, rule.Field) {
				def.Groups[i].Rules[j].Value = fmt.Sprintf("%v %s", rule.Value, w.tag)
			}
		}
	}
	return def
}
