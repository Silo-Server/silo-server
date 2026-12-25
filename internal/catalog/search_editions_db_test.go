package catalog_test

import (
	"cmp"
	"context"
	"encoding/json"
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
			words[i] = cmp.Or(map[string]string{"Seven": "7", "7": "Seven", "One": "1", "1": "One"}[words[i]], words[i])
		}
	case 6: // More than the text.
		words = append(words, editionWords[random.IntN(len(editionWords))])
	default: // Less than it.
		words = slices.Delete(words, at, at+1)
	}
	return strings.TrimSpace(strings.Join(words, " "))
}

var (
	editionWords   = []string{"Vellichor", "Harbour", "Lantern", "Thistle", "Meridian", "Quill", "Seven", "7", "One", "Lighthouse", "Orchard"}
	editionPeople  = []string{"Ada Marsh", "Ada Marshall", "Marsh Adair", "Nell Quill", "Quill Nell"}
	editionQueries = 70
)

// alikeBooks are books whose editions have titles, aliases and people that are spelled like
// those of the first one.
func alikeBooks(random *rand.Rand, n int) []randomBook {
	one := func(of []string) string { return of[random.IntN(len(of))] }
	books := randomBooks(random, n)
	for i := range books {
		title := one(editionWords) + " " + one(editionWords)
		books[i].written.title = one(editionWords) + " " + one(editionWords)
		for j := range books[i].editions {
			e := &books[i].editions[j]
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

// A viewer with limits gets from a search engine what they would if the editions they may
// not see did not exist: the same books in the same order, totals and pages. The searches
// are made of the words of all editions, the hidden ones too, and of what looks like them,
// with quotes, also ones that are never closed or not the engine's, and exclusions.
//
// With SILO_TEST_MEILISEARCH_URL set the engine is a Meilisearch.
func TestLimitedSearchAsIfHiddenEditionsDidNotExistDB(t *testing.T) {
	b := newBookTable(t)
	random := rand.New(rand.NewPCG(7, 26))
	shelf := alikeBooks(random, 30)
	type asked struct {
		query, scope, library string
		offsets               bool
	}
	var questions []asked
	for range editionQueries {
		one := func(of []string) string { return of[random.IntN(len(of))] }
		book := shelf[random.IntN(len(shelf))]
		e := book.editions[random.IntN(len(book.editions))]
		text := one(slices.Concat([]string{e.title, translationOf(e.title)}, e.aliases, e.authors))
		if random.IntN(2) == 0 {
			if like := spelledLike(random, text); like != "" {
				text = like
			}
		}
		query := one([]string{
			text, text, text + " " + one(editionWords), one(editionWords) + " " + text, text + " " + one(editionWords) + " " + one(editionWords),
			`"` + text + `"`, `"` + text, "“" + text + "”", one(editionWords) + ` "` + text, `"` + text + `" ` + one(editionWords),
			text + " -" + one(editionWords), one(editionWords) + ` -"` + text + `"`, "-" + text, strings.ToLower(text[:len(text)-1]),
		})
		questions = append(questions, asked{query, one([]string{"", "", "book", "audiobook", "ebook"}), one([]string{"", "", "open", "closed"}), random.IntN(4) == 0})
	}
	limits := map[string]limitedViewer{
		"rating":           {func(_ *bookWorld, f *catalog.AccessFilter) { f.MaxContentRating = "PG-13" }, func(e randomEdition) bool { return !e.adult }},
		"advisory age":     {func(_ *bookWorld, f *catalog.AccessFilter) { f.MaxAdvisoryAge = 10 }, func(e randomEdition) bool { return !e.adult }},
		"tag":              {func(_ *bookWorld, f *catalog.AccessFilter) { f.MaturityLimits = f.WithExcludedTags([]string{"gore"}) }, func(e randomEdition) bool { return !e.gory }},
		"allowed library":  {func(w *bookWorld, f *catalog.AccessFilter) { f.AllowedLibraryIDs = []int{w.libraries["open"]} }, func(e randomEdition) bool { return e.library == "open" }},
		"disabled library": {func(w *bookWorld, f *catalog.AccessFilter) { f.DisabledLibraryIDs = []int{w.libraries["closed"]} }, func(e randomEdition) bool { return e.library == "open" }},
		"no audiobooks":    {func(_ *bookWorld, f *catalog.AccessFilter) { f.ExcludedMediaTypes = []string{"audiobook"} }, func(e randomEdition) bool { return e.kind != "audiobook" }},
	}
	whole := b.world("whole", shelf, nil)
	described := b.translate(whole, nil)
	indexed := map[*bookWorld]catalog.CatalogSearchProvider{whole: catalog.SearchIndexOf(t, b.pool, whole.tag, whole.books)}
	// told is everything that the pages of one search say.
	told := func(ctx context.Context, search catalog.CatalogSearchProvider, w *bookWorld, account int, q asked) string {
		access := w.asked(question{library: q.library})
		request := catalog.CatalogSearchRequest{Query: q.query, ItemTypes: catalog.MediaScopeItemTypes(q.scope), Access: access, SessionAccount: account, CursorPaging: !q.offsets, Limit: 4}
		var pages []any
		for {
			page, err := search.Search(ctx, request)
			if err != nil {
				t.Fatalf("%+v: %v", q, err)
			}
			ids := []string{}
			for _, item := range page.Items {
				ids = append(ids, item.ContentID)
			}
			pages = append(pages, ids, page.Total, page.HasMore, page.Provider, page.FallbackReason)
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
	found := 0
	account := 0
	for name, viewer := range limits {
		free := b.world("free", shelf, viewer.sees)
		b.translate(free, described)
		search := catalog.SearchIndexOf(t, b.pool, free.tag, free.books)
		hiding := *whole
		account++
		for _, world := range []*bookWorld{&hiding, free} {
			world.filter = catalog.AccessFilter{UserID: b.userID}
			viewer.limit(world, &world.filter)
		}
		failures := 0
		for _, q := range questions {
			got, want := told(t.Context(), indexed[whole], &hiding, account, q), told(t.Context(), search, free, account, q)
			if got != want {
				failures++
				if failures <= 5 {
					t.Errorf("limited by %s, %+v:\nshows %s\nwants %s", name, q, got, want)
				}
			}
			if strings.Contains(want, "book") {
				found++
			}
		}
		if failures > 5 {
			t.Errorf("limited by %s, %d of %d searches differ", name, failures, len(questions))
		}
	}
	if searches := len(limits) * len(questions); found < searches/4 {
		t.Errorf("%d of %d searches found a book, which says little", found, searches)
	}
}
