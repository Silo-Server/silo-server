package catalog_test

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

// spelledLike returns a text made of the words of another that a careless comparison of the
// two takes for it, or for a part of it.
func spelledLike(random *rand.Rand, text string) string {
	words := strings.Fields(text)
	at := random.IntN(len(words))
	word := []rune(words[at])
	switch cut := 1 + random.IntN(max(len(word)-1, 1)); random.IntN(8) {
	case 0: // Another order.
		slices.Reverse(words)
	case 1: // Two words as one.
		return strings.Join(words, "")
	case 2: // One word as two.
		words[at] = string(word[:cut]) + " " + string(word[cut:])
	case 3: // One letter off.
		word[random.IntN(len(word))] = 'x'
		words[at] = string(word)
	case 4: // The start of a word.
		words[at] = string(word[:cut])
	case 5: // A number as a word, and the other way around.
		for i := range words {
			words[i] = cmp.Or(map[string]string{"Seven": "7", "7": "Seven"}[words[i]], words[i])
		}
	case 6: // More than the text.
		words = append(words, editionWords[random.IntN(len(editionWords))])
	default: // Less than it.
		words = slices.Delete(words, at, at+1)
	}
	return strings.TrimSpace(strings.Join(words, " "))
}

var (
	editionWords   = []string{"Vellichor", "Harbour", "Lantern", "Quill", "Seven", "7", "Lighthouse"}
	editionPeople  = []string{"Ada Marsh", "Ada Marshall", "Marsh Adair", "Nell Quill", "Quill Nell"}
	editionQueries = 70
)

// alikeBooks are books whose editions have titles, aliases and people that are spelled like
// those of the first one. The order of the editions' IDs says nothing about their books.
func alikeBooks(random *rand.Rand, n int) []randomBook {
	one := func(of []string) string { return of[random.IntN(len(of))] }
	books := randomBooks(random, n)
	for i := range books {
		title := one(editionWords) + " " + one(editionWords)
		books[i].written.title = one(editionWords) + " " + one(editionWords)
		for j := range books[i].editions {
			e := &books[i].editions[j]
			id := fmt.Sprintf("%08x", random.Uint32())
			if books[i].chosen == e.name {
				books[i].chosen = id
			}
			e.name = id
			like := func() string {
				if text := spelledLike(random, title); j > 0 && text != "" {
					return text
				}
				return title
			}
			e.title, e.original, e.sortTitle, e.aliases = like(), "", "", nil
			for range random.IntN(3) {
				if alias := like(); !slices.Contains(e.aliases, alias) {
					e.aliases = append(e.aliases, alias)
				}
			}
			e.authors = []string{one(editionPeople)}
			if e.kind == "audiobook" {
				e.narrators = []string{one(editionPeople)}
			}
		}
	}
	return books
}

// oneSeen is the shelf with one edition of each book that sees admits, next to those it does
// not.
func oneSeen(shelf []randomBook, sees func(randomEdition) bool) []randomBook {
	books := slices.Clone(shelf)
	for i := range books {
		seen := 0
		books[i].editions = slices.DeleteFunc(slices.Clone(books[i].editions), func(e randomEdition) bool {
			if sees(e) {
				seen++
			}
			return sees(e) && seen > 1
		})
	}
	return books
}

// translationOf is the title of a book in another language.
func translationOf(title string) string { return "Livre " + title }

// translate has the books of w known by a translation of their titles, unless an admin
// wrote those. A title is that of the edition which describes the book, and only a book
// described by the same edition as in described has a translation. It returns these editions.
func (b *bookTable) translate(w *bookWorld, described map[string]string) map[string]string {
	b.t.Helper()
	rows, err := b.pool.Query(b.t.Context(), `SELECT book.content_id, book.title, bw.source_edition_id, 0 = ANY(book.locked_fields)
		FROM media_items book JOIN book_works bw ON bw.work_content_id = book.content_id WHERE book.content_id = ANY($1)`, w.books)
	if err != nil {
		b.t.Fatal(err)
	}
	type row struct {
		ID, Title, Source string
		Locked            bool
	}
	books, err := pgx.CollectRows(rows, pgx.RowToStructByPos[row])
	if err != nil {
		b.t.Fatal(err)
	}
	sources := map[string]string{}
	for _, book := range books {
		id, source := strings.TrimPrefix(book.ID, w.tag), strings.TrimPrefix(book.Source, w.tag)
		sources[id] = source
		if !book.Locked && (described == nil || described[id] == source) {
			b.exec(`INSERT INTO media_item_aliases (content_id, title, language, kind, provider, snapshot_language) VALUES ($1, $2, 'fr', 'localized', 'test', '')`, book.ID, translationOf(book.Title))
		}
	}
	return sources
}

// A viewer with limits gets from a search what they would if the editions they may not see
// did not exist: the same books in the same order, totals and pages. The searches are made
// of the words of all editions, the hidden ones too, and of what looks like them, with
// quotes, also ones that are never closed or not the engine's, and exclusions. PostgreSQL
// answers a fifth of them, and a search engine the others. For one viewer no book has more
// than one edition that they may see, so that an index of these alone holds no others.
//
// With SILO_TEST_MEILISEARCH_URL set the engine is a Meilisearch.
func TestLimitedSearchAsIfHiddenEditionsDidNotExistDB(t *testing.T) {
	b := newBookTable(t)
	random := rand.New(rand.NewPCG(7, 26))
	shelf := alikeBooks(random, 20)
	type asked struct {
		query, scope, library string
		offsets, postgres     bool
	}
	ask := func() asked {
		one := func(of ...string) string { return of[random.IntN(len(of))] }
		q := asked{scope: one("", "", "book", "audiobook", "ebook"), library: one("", "", "open", "closed"), offsets: random.IntN(4) == 0, postgres: random.IntN(5) == 0}
		book := shelf[random.IntN(len(shelf))]
		e, word := book.editions[random.IntN(len(book.editions))], one(editionWords...)
		text := one(slices.Concat([]string{e.title, translationOf(e.title)}, e.aliases, e.authors)...)
		if random.IntN(2) == 0 {
			text = cmp.Or(spelledLike(random, text), text)
		}
		if q.postgres { // It ranks what it finds by the title.
			q.query = one(word, word, e.title, strings.ReplaceAll(e.title, " ", ""), text)
			return q
		}
		q.query = one(
			text, text, text+" "+word, word+" "+text, text+" "+word+" "+one(editionWords...),
			`"`+text+`"`, `"`+text, "“"+text+"”", word+` "`+text, `"`+text+`" `+word,
			text+" -"+word, word+` -"`+text+`"`, "-"+text, strings.ToLower(text[:len(text)-1]),
		)
		return q
	}
	limits := map[string]limitedViewer{
		"rating":           {func(_ *bookWorld, f *catalog.AccessFilter) { f.MaxContentRating = "PG-13" }, func(e randomEdition) bool { return !e.adult }},
		"advisory age":     {func(_ *bookWorld, f *catalog.AccessFilter) { f.MaxAdvisoryAge = 10 }, func(e randomEdition) bool { return !e.adult }},
		"tag":              {func(_ *bookWorld, f *catalog.AccessFilter) { f.MaturityLimits = f.WithExcludedTags([]string{"gore"}) }, func(e randomEdition) bool { return !e.gory }},
		"allowed library":  {func(w *bookWorld, f *catalog.AccessFilter) { f.AllowedLibraryIDs = []int{w.libraries["open"]} }, func(e randomEdition) bool { return e.library == "open" }},
		"disabled library": {func(w *bookWorld, f *catalog.AccessFilter) { f.DisabledLibraryIDs = []int{w.libraries["closed"]} }, func(e randomEdition) bool { return e.library == "open" }},
		"no audiobooks":    {func(_ *bookWorld, f *catalog.AccessFilter) { f.ExcludedMediaTypes = []string{"audiobook"} }, func(e randomEdition) bool { return e.kind != "audiobook" }},
	}
	type searched struct {
		*bookWorld
		index catalog.CatalogSearchProvider
	}
	postgres := catalog.NewPostgresSearchProvider(catalog.NewItemRepository(b.pool))
	// index has the world searched as it is, with translations of the books as in described.
	index := func(w *bookWorld, described map[string]string) (searched, map[string]string) {
		described = b.translate(w, described)
		return searched{w, catalog.SearchIndexOf(t, b.pool, w.tag, w.books)}, described
	}
	whole, wholeDescribed := index(b.world("whole", shelf, nil), nil)
	// told is everything that the pages of one search say.
	told := func(ctx context.Context, w searched, account int, q asked) string {
		search, provider := w.index, catalog.SearchProviderMeilisearch
		if q.postgres {
			search, provider = postgres, catalog.SearchProviderPostgres
		}
		access := w.asked(question{library: q.library})
		request := catalog.CatalogSearchRequest{Query: q.query, ItemTypes: catalog.MediaScopeItemTypes(q.scope), Access: access, SessionAccount: account, CursorPaging: !q.offsets, Limit: 4}
		var pages []any
		for {
			page, err := search.Search(ctx, request)
			if err != nil {
				t.Fatalf("%+v: %v", q, err)
			}
			if page.Provider != provider {
				t.Fatalf("%+v was answered by %s: %s", q, page.Provider, page.FallbackReason)
			}
			ids := []string{}
			for _, item := range page.Items {
				ids = append(ids, item.ContentID)
			}
			pages = append(pages, ids, page.Total, page.HasMore)
			if !page.HasMore {
				break
			}
			request.Continuation, request.Offset = page.Next, request.Offset+request.Limit
			if request.CursorPaging {
				request.Offset = 0
			}
		}
		answer, err := json.Marshal(pages)
		if err != nil {
			t.Fatal(err)
		}
		return strings.ReplaceAll(string(answer), w.tag+"-", "")
	}
	asks, found := map[bool]int{}, map[bool]int{}
	for i, name := range slices.Sorted(maps.Keys(limits)) {
		viewer := limits[name]
		hiding, described, books := whole, wholeDescribed, shelf
		if name == "disabled library" {
			books = oneSeen(shelf, viewer.sees)
			hiding, described = index(b.world("whole", books, nil), nil)
		}
		free, _ := index(b.world("free", books, viewer.sees), described)
		limited := *hiding.bookWorld
		hiding.bookWorld = &limited
		for _, world := range []searched{hiding, free} {
			world.filter = catalog.AccessFilter{UserID: b.userID}
			viewer.limit(world.bookWorld, &world.filter)
		}
		failures := 0
		for range editionQueries {
			q := ask()
			got, want := told(t.Context(), hiding, i+1, q), told(t.Context(), free, i+1, q)
			if got != want {
				failures++
				if failures <= 5 {
					t.Errorf("limited by %s, %+v:\nshows %s\nwants %s", name, q, got, want)
				}
			}
			asks[q.postgres]++
			if strings.Contains(want, "book") {
				found[q.postgres]++
			}
		}
		if failures > 5 {
			t.Errorf("limited by %s, %d of %d searches differ", name, failures, editionQueries)
		}
	}
	for postgres, asks := range asks {
		if found[postgres] < asks/4 {
			t.Errorf("%d of %d searches found a book, which says little (PostgreSQL: %v)", found[postgres], asks, postgres)
		}
	}
}

// PostgreSQL ranks the books that it finds by the titles that a viewer with limits is shown.
// These also decide whether one is exact, and no title that is spelled alike follows. Here
// the first book has its text from an edition that the viewer may not see.
func TestPostgresSearchRanksBooksByShownTitlesDB(t *testing.T) {
	b := newBookTable(t)
	search := catalog.NewPostgresSearchProvider(catalog.NewItemRepository(b.pool))
	for _, tc := range []struct {
		query                 string
		first, hidden, second randomEdition
		want                  []string
	}{
		{"silverlight", randomEdition{title: "Silverlight", year: 2001}, randomEdition{title: "Zulu", year: 2020}, randomEdition{title: "Silver Light", year: 2010}, []string{"first"}},
		{"silver", randomEdition{title: "Silver Apple", year: 2001}, randomEdition{title: "Zulu", year: 2020}, randomEdition{title: "Silver Moon", year: 2010}, []string{"first", "second"}},
		{"silver 2001", randomEdition{title: "Silver Moon", year: 2001}, randomEdition{title: "Zulu", year: 2020}, randomEdition{title: "Silver Apple", year: 2010}, []string{"first", "second"}},
		// The shorter of two titles comes first, also when the words are apart in both.
		{"silver", randomEdition{title: "Silver Moon Rising", year: 2001}, randomEdition{title: "Silver", year: 2020}, randomEdition{title: "Silver Moon", year: 2010}, []string{"second", "first"}},
		{"silver rising", randomEdition{title: "Silver Moon and Harbour Rising", year: 2001}, randomEdition{title: "Silver Dawn Rising", year: 2020}, randomEdition{title: "Silver Moon Rising", year: 2010}, []string{"second", "first"}},
	} {
		tc.first.name, tc.first.kind, tc.first.library = "first-shown", "ebook", "open"
		tc.hidden.name, tc.hidden.kind, tc.hidden.library = "first-hidden", "ebook", "closed"
		tc.second.name, tc.second.kind, tc.second.library = "second-shown", "ebook", "open"
		w := b.world("ranked", []randomBook{{name: "first", editions: []randomEdition{tc.first, tc.hidden}, chosen: tc.hidden.name}, {name: "second", editions: []randomEdition{tc.second}}}, nil)
		for _, cursors := range []bool{true, false} {
			page, err := search.Search(t.Context(), catalog.CatalogSearchRequest{Query: tc.query, Access: catalog.AccessFilter{UserID: b.userID, AllowedLibraryIDs: []int{w.libraries["open"]}}, CursorPaging: cursors, Limit: 10})
			if err != nil {
				t.Fatal(err)
			}
			found := []string{}
			for _, item := range page.Items {
				found = append(found, strings.TrimPrefix(item.ContentID, w.tag+"-"))
			}
			if !slices.Equal(found, tc.want) || page.Total != len(tc.want) {
				t.Errorf("%q with cursors %v found %v, total %d, want %v", tc.query, cursors, found, page.Total, tc.want)
			}
		}
	}
}
