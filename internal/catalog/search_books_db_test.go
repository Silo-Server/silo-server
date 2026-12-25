package catalog

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/models"
)

// A book is one result, and everything its editions were found by still finds it:
// a narrator, and the title of an edition where that differs from the book's.
func TestSearchFindsABookByItsEditionsDB(t *testing.T) {
	pool := collectionSortTestPool(t)
	ctx := t.Context()
	prefix := fmt.Sprintf("found%d", time.Now().UnixNano())
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	t.Cleanup(func() {
		for _, sql := range []string{
			`DELETE FROM media_items WHERE content_id LIKE $1 || '%'`, `DELETE FROM media_folders WHERE name = $1`, `DELETE FROM people WHERE sort_name = $1`,
		} {
			_, _ = pool.Exec(context.Background(), sql, prefix)
		}
	})
	var library int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('books', $1, true) RETURNING id`, prefix).Scan(&library); err != nil {
		t.Fatal(err)
	}
	book, recording, ebook := prefix+"-book", prefix+"-recording", prefix+"-ebook"
	exec(`INSERT INTO media_items (content_id, type, title) VALUES ($1, 'book', 'Vellichor Harbour'), ($2, 'audiobook', 'Thistledown Meridian'), ($3, 'ebook', 'Vellichor Harbour')`, book, recording, ebook)
	for _, id := range []string{book, recording, ebook} {
		exec(`INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, id, library)
	}
	exec(`INSERT INTO book_editions (edition_content_id, work_content_id, link_source) VALUES ($2, $1, 'manual'), ($3, $1, 'manual')`, book, recording, ebook)
	personID := time.Now().UnixNano()
	exec(`INSERT INTO people (id, name, sort_name) VALUES ($1, 'Ottoline Quarrington', $2), ($1 + 1, 'Percival Underhill', $2)`, personID, prefix)
	exec(`INSERT INTO item_people (id, content_id, person_id, kind) VALUES ($1, $2, $1, $4), ($1 + 1, $3, $1, $4)`, personID, book, recording, int(models.PersonKindNarrator))

	viewer := AccessFilter{UserID: 1, AllowedLibraryIDs: []int{library}}
	noAudiobooks := viewer
	noAudiobooks.ExcludedMediaTypes = []string{"audiobook"}
	searches := map[string]CatalogSearchProvider{"PostgreSQL": NewPostgresSearchProvider(NewItemRepository(pool))}
	ofTheRecording := []string{"thistledown meridian", "meridian", "thistledwn meridan"}
	queries := append([]string{"vellichor harbour", "vellichor"}, ofTheRecording...)

	index := newSearchIndexOf(t, pool, prefix, []string{book})
	if index.url != "" {
		searches["Meilisearch"] = index.search(t, index.ids)
	}
	for name, search := range searches {
		found := queries
		if name == "Meilisearch" {
			// PostgreSQL finds people in their own results, for every kind of item.
			found = append(slices.Clone(queries), "ottoline quarrington")
		}
		for _, query := range found {
			for _, tc := range []struct {
				scope string
				view  AccessFilter
				want  []string
			}{
				{"", viewer, []string{book}}, {"audiobook", viewer, []string{book}}, {"ebook", viewer, []string{book}}, {"book", viewer, []string{book}},
				{"video", viewer, []string{}}, {"audiobook", noAudiobooks, []string{}}, {"ebook", noAudiobooks, []string{book}},
			} {
				if len(tc.view.ExcludedMediaTypes) > 0 && (slices.Contains(ofTheRecording, query) || query == "ottoline quarrington") {
					tc.want = []string{}
				}
				result, err := search.Search(ctx, CatalogSearchRequest{Query: query, ItemTypes: MediaScopeItemTypes(tc.scope), Access: tc.view, CursorPaging: true, Limit: 10})
				if err != nil {
					t.Fatal(err)
				}
				if got := contentIDsFromMediaItems(result.Items); !slices.Equal(got, tc.want) || result.Total != len(tc.want) {
					t.Errorf("%s: %q in scope %q found %v, total %d, want %v", name, query, tc.scope, got, result.Total, tc.want)
				}
			}
		}
	}

	// The search document, and the change of an edition that reaches it.
	indexer := &CatalogSearchIndexer{pool: pool}
	if err := NewItemRepository(pool).WithActiveSearchProvider(SearchProviderMeilisearch).ReplacePeople(ctx, ebook, []models.ItemPerson{{Person: models.Person{ID: personID + 1}, Kind: models.PersonKindAuthor}}); err != nil {
		t.Fatal(err)
	}
	var queued bool
	if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM catalog_search_index_events WHERE content_id = $1)`, ebook).Scan(&queued); err != nil || !queued {
		t.Errorf("new credits of an edition queued a search event = %v, %v", queued, err)
	}
	titles, err := indexer.withBooksOfTitles(ctx, []string{ebook})
	if err != nil {
		t.Fatal(err)
	}
	docs, err := indexer.LoadDocumentsByIDs(ctx, titles, nil, DefaultMeilisearchEmbedder, false, false)
	if err != nil || len(docs) != 1 || docs[0].ContentID != book {
		t.Fatalf("documents after a change of an edition: %+v, %v", docs, err)
	}
	if !slices.Contains(docs[0].TitleVariants, "Thistledown Meridian") || !slices.Equal(slices.Sorted(slices.Values(docs[0].People)), []string{"Ottoline Quarrington", "Percival Underhill"}) {
		t.Errorf("the book's document lacks a title or a person of an edition: %+v", docs[0])
	}
	if !slices.Equal(docs[0].EditionFormats, []string{"audiobook", "ebook"}) || !slices.Equal(docs[0].EditionRatingAges, []int32{noEditionAge}) || !slices.Equal(docs[0].EditionAdvisoryAges, []int32{noEditionAge}) {
		t.Errorf("the book's document lacks what its editions have: %+v", docs[0])
	}
}

// What a viewer may not see does not find a book, and what they may see does. The text
// on the row of this book, and in its search document, is that of the recording.
func TestSearchFindsABookByWhatTheViewerSeesDB(t *testing.T) {
	pool := collectionSortTestPool(t)
	ctx := t.Context()
	prefix := fmt.Sprintf("seen%d", time.Now().UnixNano())
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	t.Cleanup(func() {
		for _, sql := range []string{
			`DELETE FROM media_items WHERE content_id LIKE $1 || '%'`, `DELETE FROM media_folders WHERE name = $1`, `DELETE FROM people WHERE sort_name = $1`,
		} {
			_, _ = pool.Exec(context.Background(), sql, prefix)
		}
	})
	var open, closed int
	for _, library := range []*int{&open, &closed} {
		if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('books', $1, true) RETURNING id`, prefix).Scan(library); err != nil {
			t.Fatal(err)
		}
	}
	book, recording, ebook := prefix+"-book", prefix+"-recording", prefix+"-ebook"
	exec(`INSERT INTO media_items (content_id, type, title, original_title, overview, genres, content_rating_age) VALUES
		($1, 'book', 'Thistledown Meridian', 'Distelwolle', 'Lighthouses, a cartographer and more lighthouses.', '{Nautical}', NULL),
		($2, 'audiobook', 'Thistledown Meridian', 'Distelwolle', 'Lighthouses, a cartographer and more lighthouses.', '{Nautical}', 17),
		($3, 'ebook', 'Vellichor Harbour', 'Windjammer', 'Umbrellas, an apothecary and more umbrellas.', '{Whimsical}', 8)`, book, recording, ebook)
	exec(`INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $4), ($2, $4), ($1, $5), ($3, $5)`, book, recording, ebook, closed, open)
	exec(`INSERT INTO book_editions (edition_content_id, work_content_id, link_source, shown_order) VALUES ($2, $1, 'manual', 1), ($3, $1, 'manual', 2)`, book, recording, ebook)
	exec(`INSERT INTO book_works (work_content_id, source_edition_id) VALUES ($1, $2)`, book, recording)
	exec(`INSERT INTO media_item_aliases (content_id, title, language, kind, provider, snapshot_language)
		VALUES ($1, 'Flocon Errant', 'fr', 'localized', 'test', ''), ($2, 'Silberdistel', 'de', 'alternate', 'test', ''), ($2, 'Harbour Vellichor', 'en', 'alternate', 'test', ''),
		($3, 'Boekenhaven', 'nl', 'alternate', 'test', '')`, book, recording, ebook)
	personID := time.Now().UnixNano()
	exec(`INSERT INTO people (id, name, sort_name) VALUES ($1, 'Ottoline Quarrington', $2), ($1 + 1, 'Percival Underhill', $2)`, personID, prefix)
	exec(`INSERT INTO item_people (id, content_id, person_id, kind) VALUES ($1, $2, $1, $5), ($1 + 1, $3, $1, $5), ($1 + 3, $4, $1 + 1, $6)`,
		personID, book, recording, ebook, int(models.PersonKindNarrator), int(models.PersonKindAuthor))

	index := newSearchIndexOf(t, pool, prefix, []string{book})
	index.everything = true
	searches := map[string]CatalogSearchProvider{"PostgreSQL": NewPostgresSearchProvider(NewItemRepository(pool)), "Meilisearch": index.search(t, index.ids)}
	finds := func(name string, viewer AccessFilter, query string, want bool) {
		t.Helper()
		result, err := searches[name].Search(ctx, CatalogSearchRequest{Query: query, Access: viewer, CursorPaging: true, Limit: 10})
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(strings.ToLower(name), result.Provider) {
			t.Fatalf("%s answered for %s: %s", result.Provider, name, result.FallbackReason)
		}
		if got := slices.Contains(contentIDsFromMediaItems(result.Items), book); got != want || result.Total != len(result.Items) {
			t.Errorf("%s: %q found the book = %v, total %d, want %v", name, query, got, result.Total, want)
		}
	}
	// Overviews are not in the index, and PostgreSQL finds people in their own results.
	inBoth := func(both []string, more map[string]string) map[string][]string {
		return map[string][]string{"PostgreSQL": append(slices.Clone(both), more["PostgreSQL"]), "Meilisearch": append(slices.Clone(both), more["Meilisearch"])}
	}
	ofTheEbook := inBoth([]string{"vellichor harbour", "vellichor", "velichor harbor", "windjammer", "boekenhaven"},
		map[string]string{"PostgreSQL": "umbrellas", "Meilisearch": "percival underhill"})
	ofTheRecording := inBoth([]string{"thistledown meridian", "thistledown", "thistledwn meridan", "distelwolle", "silberdistel", "flocon errant"},
		map[string]string{"PostgreSQL": "lighthouses", "Meilisearch": "ottoline quarrington"})
	limited := map[string]AccessFilter{
		"a library":     {AllowedLibraryIDs: []int{open}},
		"a rating":      {MaturityLimits: access.MaturityLimits{MaxContentRating: "PG-13"}},
		"no recordings": {ExcludedMediaTypes: []string{"audiobook"}},
	}
	for name := range searches {
		for limit, viewer := range limited {
			t.Run(name+" with "+limit, func(t *testing.T) {
				for _, query := range ofTheEbook[name] {
					finds(name, viewer, query, true)
				}
				for _, query := range ofTheRecording[name] {
					finds(name, viewer, query, false)
				}
				// PostgreSQL finds it by the first word alone, which says nothing of the
				// second.
				finds(name, viewer, "harbour thistledown", name == "PostgreSQL")
				if name == "Meilisearch" {
					// A word tells the viewer nothing, whether only a hidden text has it or
					// none, and also when they leave it out.
					for _, word := range []string{"thistledown", "quarrington", "zebra"} {
						finds(name, viewer, "vellichor harbour "+word, false)
					}
				}
			})
		}
		// PostgreSQL reads the aliases of editions only for limited viewers.
		for _, query := range append(slices.DeleteFunc(ofTheRecording[name], func(query string) bool { return name == "PostgreSQL" && query == "silberdistel" }), "vellichor harbour", "windjammer") {
			finds(name, AccessFilter{}, query, true)
			finds(name, AccessFilter{AllowedLibraryIDs: []int{open, closed}}, query, true)
		}
	}

	// What an admin wrote on the book is shown to all of its viewers.
	exec(`UPDATE media_items SET title = 'Cinnabar Lagoon', overview = 'Sextants and more sextants.', locked_fields = ARRAY[$2::int, $3::int] WHERE content_id = $1`, book, fieldNameLocked, fieldOverviewLocked)
	index = newSearchIndexOf(t, pool, prefix+"-locked", []string{book})
	index.everything = true
	searches["Meilisearch"] = index.search(t, index.ids)
	for name := range searches {
		finds(name, limited["a library"], "cinnabar lagoon", true)
	}
	finds("PostgreSQL", limited["a library"], "sextants", true)
	finds("PostgreSQL", limited["a library"], "umbrellas", false)
}

// The books that only a hidden title finds leave no gap in the pages of a search, and the
// total does not count them.
func TestSearchPagesLeaveOutBooksOfHiddenTitlesDB(t *testing.T) {
	shelf := newBookshelf(t)
	var books, want []string
	for i := range 9 {
		book := fmt.Sprintf("%s-%d", shelf.id("paged"), i)
		books = append(books, book)
		shown, hidden := "Marzipan Almanac", "Quillfeather"
		if i%3 != 0 {
			shown, hidden = hidden, shown
		} else {
			want = append(want, book)
		}
		for _, item := range []struct {
			id, kind, title string
			age             int
		}{{book, "book", hidden, 0}, {book + "/ebook", "ebook", shown, 8}, {book + "/recording", "audiobook", hidden, 17}} {
			if _, err := shelf.pool.Exec(t.Context(), `INSERT INTO media_items (content_id, type, title, content_rating_age) VALUES ($1, $2, $3, NULLIF($4, 0))`, item.id, item.kind, item.title, item.age); err != nil {
				t.Fatal(err)
			}
			if _, err := shelf.pool.Exec(t.Context(), `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, item.id, shelf.folders["a"]); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := shelf.pool.Exec(t.Context(), `INSERT INTO book_editions (edition_content_id, work_content_id, link_source) VALUES ($1 || '/ebook', $1, 'manual'), ($1 || '/recording', $1, 'manual')`, book); err != nil {
			t.Fatal(err)
		}
	}
	index := newSearchIndexOf(t, shelf.pool, shelf.prefix+"paged", books)
	index.everything = true
	filter := AccessFilter{UserID: shelf.userID, MaturityLimits: access.MaturityLimits{MaxContentRating: "PG-13"}}
	for _, query := range []string{"marzipan", "marzip", "marzipna"} {
		for _, told := range searchShelfIndex(t, index.search(t, books), shelf.userID, query, filter) {
			if told.how == "whole" && (!slices.Equal(slices.Sorted(slices.Values(told.ids)), want) || told.total != len(want) || told.hasMore) {
				t.Errorf("%q found %+v, want %v", query, told, want)
			}
			if told.total > len(want) || told.how == "first page" && len(told.ids) != len(want) {
				t.Errorf("%q tells of books that a hidden title found: %+v", query, told)
			}
		}
	}
}

// A search engine answers with a bounded number of hits. Books that the viewer may
// not see must not take up all of it.
func TestHiddenBooksLeaveRoomInASearchDB(t *testing.T) {
	if os.Getenv("SILO_TEST_MEILISEARCH_URL") == "" {
		t.Skip("SILO_TEST_MEILISEARCH_URL is not set: only a search engine applies the filter")
	}
	shelf := newBookshelf(t)
	ctx := t.Context()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := shelf.pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	type edition struct {
		format        string
		age, advisory any
	}
	var books []string
	add := func(name string, editions ...edition) {
		t.Helper()
		book := shelf.id(name)
		books = append(books, book)
		exec(`INSERT INTO media_items (content_id, type, title) VALUES ($1, 'book', 'Marzipan')`, book)
		for i, e := range editions {
			id := fmt.Sprintf("%s/%d", book, i)
			exec(`INSERT INTO media_items (content_id, type, title, content_rating_age, advisory_age) VALUES ($1, $2, 'Marzipan', $3, $4)`, id, e.format, e.age, e.advisory)
			exec(`INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, id, shelf.folders["a"])
			exec(`INSERT INTO book_editions (edition_content_id, work_content_id, link_source) VALUES ($1, $2, 'manual')`, id, book)
			exec(`UPDATE media_item_libraries SET first_seen_at = now() WHERE content_id = $1`, id) // Gives the book the library.
		}
	}
	for i := range 4 {
		add(fmt.Sprintf("a hidden recording %d", i), edition{"audiobook", 17, 17})
	}
	add("b visible", edition{"audiobook", 17, 17}, edition{"ebook", 8, 8})
	add("c without ages", edition{"audiobook", 17, 17}, edition{"ebook", nil, nil})
	index := newSearchIndexOf(t, shelf.pool, shelf.prefix+"room", books)
	client, err := newMeilisearchClient(index.url, "", 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	task, err := client.UpdateSettings(ctx, index.uid, map[string]any{"pagination": map[string]any{"maxTotalHits": 2}})
	if err == nil {
		err = client.WaitTask(ctx, task)
	}
	if err != nil {
		t.Fatal(err)
	}
	search := index.search(t, books)
	for name, tc := range map[string]struct {
		limit func(*AccessFilter)
		scope string
		want  []string
	}{
		"rating":                     {limit: func(f *AccessFilter) { f.MaxContentRating = "PG-13" }, want: []string{"b-visible"}},
		"rating or none":             {limit: func(f *AccessFilter) { f.MaxContentRating, f.AllowUnratedContent = "PG-13", true }, want: []string{"b-visible", "c-without-ages"}},
		"advisory age or none":       {limit: func(f *AccessFilter) { f.MaxAdvisoryAge = 10 }, want: []string{"b-visible", "c-without-ages"}},
		"advisory age":               {limit: func(f *AccessFilter) { f.MaxAdvisoryAge, f.RequireAdvisoryAge = 10, true }, want: []string{"b-visible"}},
		"no audiobooks":              {limit: func(f *AccessFilter) { f.ExcludedMediaTypes = []string{"audiobook"} }, want: []string{"b-visible", "c-without-ages"}},
		"a rating, and only ebooks":  {limit: func(f *AccessFilter) { f.MaxContentRating = "R" }, scope: "ebook", want: []string{"b-visible"}},
		"a rating, and among ebooks": {limit: func(f *AccessFilter) { f.MaxContentRating, f.AllowUnratedContent = "R", true }, scope: "ebook", want: []string{"b-visible", "c-without-ages"}},
	} {
		filter := AccessFilter{UserID: shelf.userID}
		tc.limit(&filter)
		found, err := search.Search(ctx, CatalogSearchRequest{Query: "marzipan", ItemTypes: MediaScopeItemTypes(tc.scope), Access: filter, CursorPaging: true, Limit: 10})
		if err != nil {
			t.Fatal(err)
		}
		got := contentIDsFromMediaItems(found.Items)
		for i := range got {
			got[i] = strings.TrimPrefix(got[i], shelf.prefix+"-")
		}
		slices.Sort(got)
		if found.Provider != SearchProviderMeilisearch || !slices.Equal(got, tc.want) || found.Total != len(tc.want) {
			t.Errorf("limited by %s, %s found %v, total %d, want %v", name, found.Provider, got, found.Total, tc.want)
		}
	}
}

// An index limited to a format keeps to it through the setting that the admin
// page reads and writes back.
func TestSearchIndexTypesKeepTheirFormat(t *testing.T) {
	for stored, want := range map[string][]string{
		"audiobook": {"book", "audiobook"}, "ebook,movie": {"book", "ebook", "movie"}, "book": {"book", "audiobook", "ebook"}, "movie,series": {"movie", "series"}, "all": nil,
	} {
		types, err := NormalizeCatalogSearchIndexTypesValue(stored)
		if err != nil || !slices.Equal(types, want) {
			t.Errorf("%q reads as %v, %v, want %v", stored, types, err, want)
		}
		again, err := NormalizeCatalogSearchIndexTypesValue(FormatCatalogSearchIndexTypesValue(types))
		slices.Sort(again)
		slices.Sort(types)
		if err != nil || !slices.Equal(again, types) {
			t.Errorf("%q is written back as %v, %v, want %v", stored, again, err, types)
		}
	}
}

// Quotes and exclusions of a viewer with limits are applied to what they may read, each
// text on its own, and by one engine on every page. A search that cannot return books, and
// that of a viewer without limits, reach Meilisearch as they were typed.
func TestSearchOperatorsReadWhatTheViewerSeesDB(t *testing.T) {
	shelf := newBookshelf(t)
	ctx := t.Context()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := shelf.pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	add := func(name, kind, title, original string, age any) string {
		t.Helper()
		exec(`INSERT INTO media_items (content_id, type, title, original_title, genres, content_rating_age) VALUES ($1, $2, $3, $4, '{Fantasy}', $5)`, shelf.id(name), kind, title, original, age)
		exec(`INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, shelf.id(name), shelf.folders["a"])
		return shelf.id(name)
	}
	movie, series := add("film", "movie", "Vellichor Harbour", "Windjammer", 8), add("show", "series", "Vellichor Harbour", "Windjammer", 8)
	exec(`UPDATE media_items SET overview = 'Seven lanterns and a quay.' WHERE content_id = $1`, movie)
	book := add("volume", "book", "Harbour Vellichor", "Thistledown", nil)
	exec(`INSERT INTO book_editions (edition_content_id, work_content_id, link_source, shown_order) VALUES ($1, $3, 'manual', 1), ($2, $3, 'manual', 2)`,
		add("recording", "audiobook", "Harbour Vellichor", "Thistledown", 17), add("ebook", "ebook", "Vellichor Harbour", "Windjammer", 8), book)
	exec(`INSERT INTO episodes (content_id, series_id, season_number, episode_number, title, overview) VALUES ($1 || '/1', $1, 1, 1, 'Vellichor Harbour', 'Dusk umbrellas, dusk umbrellas.')`, series)
	exec(`INSERT INTO episode_libraries (episode_id, media_folder_id) VALUES ($1 || '/1', $2)`, series, shelf.folders["a"])

	var asked []string
	index := newSearchIndexOf(t, shelf.pool, shelf.prefix+"operators", []string{movie, series, book})
	index.everything = true
	index.asked = func(query string) { asked = append(asked, query) }
	search := index.search(t, index.ids)
	every := []string{movie, series, book}
	limited := AccessFilter{UserID: shelf.userID, MaturityLimits: access.MaturityLimits{MaxContentRating: "PG-13"}}
	for _, tc := range []struct {
		query string
		want  []string
	}{
		{`"vellichor harbour"`, every},
		{`"harbour vellichor"`, nil},  // The recording's title.
		{`"harbour windjammer"`, nil}, // The end of one text and the start of another.
		{`vellichor -"harbour windjammer"`, every},
		{`vellichor -"harbour vellichor"`, every},
		{`vellichor -thistledown`, every},
		{`vellichor -zebra`, every},
		{`vellichor -"7 lanterns"`, []string{series, book}}, // Numbers can be words.
		{`vellichor -"lanterns a quay"`, []string{series, book}},
		{`vellichor -lantern`, every},
		{`vellichor -fantasy`, every}, // PostgreSQL finds nothing by a genre either.
		{`vellichor -windjammer`, nil},
		{`-vellichor`, nil},
	} {
		asked = nil
		var found []string
		request := CatalogSearchRequest{Query: tc.query, ItemTypes: []string{"movie", "series", "book", "audiobook", "ebook"}, Access: limited, CursorPaging: true, Limit: 1}
		for {
			page, err := search.Search(ctx, request)
			if err != nil {
				t.Fatal(err)
			}
			if page.Provider != SearchProviderPostgres || page.FallbackReason != "" {
				t.Fatalf("%s was answered by %s: %q", tc.query, page.Provider, page.FallbackReason)
			}
			found = append(found, contentIDsFromMediaItems(page.Items)...)
			if page.Total != len(tc.want) && request.Continuation == nil {
				t.Errorf("%s has a total of %d, want %d", tc.query, page.Total, len(tc.want))
			}
			if request.Continuation = page.Next; page.Next == nil {
				break
			}
		}
		slices.Sort(found)
		if want := slices.Sorted(slices.Values(tc.want)); !slices.Equal(found, want) || len(asked) > 0 {
			t.Errorf("%s found %v, want %v; Meilisearch was asked %q", tc.query, found, want, asked)
		}
	}

	// An episode is told apart by its title and overview.
	for query, want := range map[string]int{`"vellichor harbour"`: 1, `"dusk umbrellas"`: 1, `vellichor -"dusk umbrellas"`: 0, `vellichor -zebra`: 1} {
		page, err := search.Search(ctx, CatalogSearchRequest{Query: query, ItemTypes: []string{"episode", "book"}, Access: limited, CursorPaging: true, Limit: 10})
		if err != nil {
			t.Fatal(err)
		}
		episodes := slices.DeleteFunc(contentIDsFromMediaItems(page.Items), func(id string) bool { return id == book })
		if len(episodes) != want {
			t.Errorf("%s found the episodes %v, want %d", query, episodes, want)
		}
	}

	for name, request := range map[string]CatalogSearchRequest{
		"movies for a viewer with limits": {ItemTypes: MediaScopeItemTypes(MediaScopeVideo), Access: limited},
		"a viewer without limits":         {Access: AccessFilter{UserID: shelf.userID}},
		"a library, without limits":       {Access: AccessFilter{UserID: shelf.userID, AllowedLibraryIDs: []int{shelf.folders["a"]}, Viewer: &AccessFilter{UserID: shelf.userID}}},
	} {
		asked = nil
		request.Query, request.CursorPaging, request.Limit = `vellichor -"harbour windjammer"`, true, 10
		page, err := search.Search(ctx, request)
		if err != nil {
			t.Fatal(err)
		}
		if ids := contentIDsFromMediaItems(page.Items); page.Provider != SearchProviderMeilisearch || !slices.Contains(ids, movie) || !slices.Contains(ids, series) || len(asked) == 0 || asked[0] != request.Query {
			t.Errorf("%s: %s found %v for %q", name, page.Provider, ids, asked)
		}
	}
}
