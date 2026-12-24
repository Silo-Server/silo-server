package catalog

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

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
	exec(`INSERT INTO people (id, name, sort_name) VALUES ($1, 'Ottoline Quarrington', $2)`, personID, prefix)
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
				// The title of an edition the viewer may not see does not find its
				// book. An index has one document for the book, whoever searches.
				if name == "PostgreSQL" && len(tc.view.ExcludedMediaTypes) > 0 && slices.Contains(ofTheRecording, query) {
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
	titles, err := indexer.withBooksOfTitles(ctx, []string{recording})
	if err != nil {
		t.Fatal(err)
	}
	docs, err := indexer.LoadDocumentsByIDs(ctx, titles, nil, DefaultMeilisearchEmbedder, false, false)
	if err != nil || len(docs) != 1 || docs[0].ContentID != book {
		t.Fatalf("documents after a change of an edition: %+v, %v", docs, err)
	}
	if !slices.Contains(docs[0].TitleVariants, "Thistledown Meridian") || !slices.Contains(docs[0].People, "Ottoline Quarrington") {
		t.Errorf("the book's document lacks its edition's title or narrator: %+v", docs[0])
	}
	if !slices.Equal(docs[0].EditionFormats, []string{"audiobook", "ebook"}) || !slices.Equal(docs[0].EditionRatingAges, []int32{noEditionAge}) || !slices.Equal(docs[0].EditionAdvisoryAges, []int32{noEditionAge}) {
		t.Errorf("the book's document lacks what its editions have: %+v", docs[0])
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
