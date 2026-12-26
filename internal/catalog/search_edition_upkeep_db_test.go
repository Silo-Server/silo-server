package catalog

import (
	"context"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/access"
)

// The index lags behind the catalog. What it finds of an edition goes to the book that has
// the edition now, and to none when the viewer may no longer see it.
func TestSearchOfAStaleIndexDB(t *testing.T) {
	shelf := newBookshelf(t)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := shelf.pool.Exec(t.Context(), sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	add := func(id, kind, title string, age any) string {
		t.Helper()
		id = shelf.id(id)
		exec(`INSERT INTO media_items (content_id, type, title, content_rating_age) VALUES ($1, $2, $3, $4)`, id, kind, title, age)
		exec(`INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, id, shelf.folders["a"])
		return id
	}
	link := func(edition, book string, order int) {
		t.Helper()
		exec(`INSERT INTO book_editions (edition_content_id, work_content_id, link_source, shown_order) VALUES ($1, $2, 'manual', $3)
			ON CONFLICT (edition_content_id) DO UPDATE SET work_content_id = EXCLUDED.work_content_id, shown_order = EXCLUDED.shown_order`, edition, book, order)
	}
	first, second := add("first", "book", "Vellichor Harbour", nil), add("second", "book", "Marzipan Almanac", nil)
	ebook, other := add("first-ebook", "ebook", "Vellichor Harbour", 8), add("second-ebook", "ebook", "Marzipan Almanac", 8)
	recording := add("recording", "audiobook", "Thistledown Meridian", 8)
	link(ebook, first, 1)
	link(other, second, 1)
	link(recording, second, 2)
	index := newSearchIndexOf(t, shelf.pool, shelf.prefix+"stale", []string{first, second})
	search := index.search(t, index.ids)
	check := func(when, query string, want ...string) {
		t.Helper()
		page, err := search.Search(t.Context(), CatalogSearchRequest{Query: query, Access: AccessFilter{MaturityLimits: access.MaturityLimits{MaxContentRating: "PG-13"}}, CursorPaging: true, Limit: 10})
		if err != nil {
			t.Fatal(err)
		}
		if got := contentIDsFromMediaItems(page.Items); page.Provider != SearchProviderMeilisearch || !slices.Equal(got, want) || page.Total != len(want) {
			t.Errorf("%s, %s found %v for %q, total %d, want %v", when, page.Provider, got, query, page.Total, want)
		}
	}
	check("as indexed", "vellichor", first)
	check("as indexed", "thistledown", second)
	link(recording, first, 1) // It describes the first book now.
	check("after an edition moved", "thistledown", first)
	check("after another edition describes the book", "vellichor", first)
	exec(`UPDATE media_items SET content_rating_age = 17 WHERE content_id = $1`, recording)
	check("after an edition was rated", "thistledown")
	check("after another edition of the book was rated", "vellichor", first)
	exec(`DELETE FROM book_editions WHERE edition_content_id = $1`, ebook)
	check("after an edition lost its book", "vellichor")
	exec(`DELETE FROM media_items WHERE content_id = $1`, other)
	check("after an edition was deleted", "marzipan")
}

// Every change of the links between books and editions, of their order and of an admin's
// locks queues what the index has to load again: after it, the documents are those that a
// full rebuild writes.
func TestSearchDocumentsFollowBooksAndEditionsDB(t *testing.T) {
	pool := collectionSortTestPool(t)
	ctx := t.Context()
	prefix := fmt.Sprintf("upkeep%d", time.Now().UnixNano())
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id LIKE $1 || '%'`, prefix)
	})
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	const books, editions = 4, 9
	book := func(i int) string { return fmt.Sprintf("%s-book%d", prefix, i) }
	edition := func(i int) string { return fmt.Sprintf("%s-edition%d", prefix, i) }
	for i := range books {
		exec(`INSERT INTO media_items (content_id, type, title) VALUES ($1, 'book', $2)`, book(i), fmt.Sprintf("Book %d", i))
		exec(`INSERT INTO media_item_aliases (content_id, title, language, kind, provider, snapshot_language) VALUES ($1, $2, 'fr', 'localized', 'test', '')`, book(i), fmt.Sprintf("Livre %d", i))
	}
	for i := range editions {
		exec(`INSERT INTO media_items (content_id, type, title) VALUES ($1, $2, $3)`, edition(i), editionItemTypes[i%2], fmt.Sprintf("Edition %d", i))
	}
	indexer := &CatalogSearchIndexer{pool: pool}
	digests := func(docs []catalogSearchDocument, err error) map[string]string {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		of := map[string]string{}
		for _, doc := range docs {
			if strings.HasPrefix(doc.ContentID, prefix) {
				of[strings.TrimPrefix(doc.ContentID, prefix+"-")] = doc.Editions + " " + doc.EditionID + " " + doc.DocDigest
			}
		}
		return of
	}
	rebuilt := func() map[string]string {
		t.Helper()
		all := digests(indexer.LoadDocumentsAfter(ctx, prefix, 100, nil, DefaultMeilisearchEmbedder, false, false))
		maps.Copy(all, digests(indexer.loadEditionDocumentsAfter(ctx, prefix, 100, nil, DefaultMeilisearchEmbedder, false, false)))
		return all
	}
	index := rebuilt()
	// change runs sql on a server that searches with Meilisearch, which only this
	// transaction sees, and gives the index the documents that were queued.
	change := func(sql string, args ...any) {
		t.Helper()
		var queued []string
		if err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
			var before *string
			if err := tx.QueryRow(ctx, `SELECT (SELECT value FROM server_settings WHERE key = 'catalog.search.provider')`).Scan(&before); err != nil {
				return err
			}
			for _, statement := range []struct {
				sql  string
				args []any
			}{{`INSERT INTO server_settings (key, value) VALUES ('catalog.search.provider', 'meilisearch') ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value`, nil}, {sql, args}} {
				if _, err := tx.Exec(ctx, statement.sql, statement.args...); err != nil {
					return fmt.Errorf("%s: %w", statement.sql, err)
				}
			}
			rows, err := tx.Query(ctx, `DELETE FROM catalog_search_index_events WHERE content_id LIKE $1 || '%' RETURNING content_id`, prefix)
			if err != nil {
				return err
			}
			if queued, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil {
				return err
			}
			if before == nil {
				_, err = tx.Exec(ctx, `DELETE FROM server_settings WHERE key = 'catalog.search.provider'`)
			} else {
				_, err = tx.Exec(ctx, `UPDATE server_settings SET value = $1 WHERE key = 'catalog.search.provider'`, *before)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		titles, err := indexer.withBooksOfTitles(ctx, queued)
		if err != nil {
			t.Fatal(err)
		}
		loaded := digests(indexer.LoadDocumentsByIDs(ctx, titles, nil, DefaultMeilisearchEmbedder, false, false))
		for _, title := range titles {
			delete(index, strings.TrimPrefix(title, prefix+"-"))
		}
		maps.Copy(index, loaded)
		if want := rebuilt(); !maps.Equal(index, want) {
			t.Fatalf("after %s with %v, which queued %v, the index has\n%v\nwant\n%v", sql, args, queued, index, want)
		}
	}
	random := rand.New(rand.NewPCG(3, 26))
	kinds := map[string]int{}
	for range 60 {
		e, b := edition(random.IntN(editions)), book(random.IntN(books))
		switch random.IntN(9) {
		case 0, 1, 2, 3:
			change(`INSERT INTO book_editions (edition_content_id, work_content_id, link_source, shown_order)
				SELECT edition.content_id, book.content_id, 'manual', $3 FROM media_items edition, media_items book WHERE edition.content_id = $1 AND book.content_id = $2
				ON CONFLICT (edition_content_id) DO UPDATE SET work_content_id = EXCLUDED.work_content_id, shown_order = EXCLUDED.shown_order`, e, b, 1+random.IntN(2))
		case 4:
			change(`UPDATE book_editions SET shown_order = 3 - LEAST(shown_order, 2) WHERE work_content_id = $1`, b)
		case 5:
			change(`UPDATE media_items SET locked_fields = CASE WHEN locked_fields = '{}' THEN '{0,2}'::integer[] ELSE '{}' END WHERE content_id = $1`, b)
		case 6: // A group moves.
			change(`UPDATE book_editions SET work_content_id = $2 WHERE work_content_id = $1 AND EXISTS (SELECT 1 FROM media_items WHERE content_id = $2)`, book(random.IntN(books)), b)
		case 7:
			change(`DELETE FROM book_editions WHERE edition_content_id = $1`, e)
		case 8:
			if random.IntN(4) == 0 {
				// Whoever deletes an item without a book queues it, as for a movie.
				change(`DELETE FROM media_items WHERE content_id = (SELECT edition_content_id FROM book_editions WHERE edition_content_id = $1)`, e)
			}
		}
		for _, stored := range index {
			kinds[strings.SplitN(stored, " ", 2)[0]]++
		}
	}
	if kinds[documentOfAllEditions] == 0 || kinds[documentOfOneEdition] == 0 || kinds[documentOfOnlyEdition] == 0 || kinds[""] == 0 {
		t.Errorf("the changes made documents of these kinds only: %v", kinds)
	}
}

// The embedding of a book is made of the edition that describes it. Of the documents of its
// editions only that one's has it, or a search by meaning would tell of a hidden edition.
func TestOnlyTheDescribingEditionHasTheEmbeddingDB(t *testing.T) {
	shelf := newBookshelf(t)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := shelf.pool.Exec(t.Context(), sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	book := shelf.id("rating or library")
	editions := shelf.visible(shelfViewer{}, forList, true)
	editions = slices.DeleteFunc(editions, func(id string) bool { return id == book || !strings.HasPrefix(id, book) })
	slices.Sort(editions)
	if len(editions) != 2 {
		t.Fatalf("the editions of %s are %q", book, editions)
	}
	exec(`UPDATE book_editions SET shown_order = CASE edition_content_id WHEN $2 THEN 1 ELSE 2 END WHERE work_content_id = $1`, book, editions[1])
	exec(`INSERT INTO media_item_embeddings (media_item_id, embedding, model, canonical_text) SELECT $1, array_fill(1, ARRAY[3072])::vector, 'test-model', ''`, book)
	indexer := &CatalogSearchIndexer{pool: shelf.pool}
	docs, err := indexer.LoadDocumentsByIDs(t.Context(), append(editions, book), nil, DefaultMeilisearchEmbedder, true, false)
	if err != nil {
		t.Fatal(err)
	}
	with := []string{}
	for _, doc := range docs {
		if catalogSearchDocumentHasVector(doc) {
			with = append(with, doc.ContentID)
		} else if _, optedOut := doc.Vectors[DefaultMeilisearchEmbedder]; !optedOut {
			t.Errorf("the document %s says nothing of its vector, which Meilisearch refuses", doc.ContentID)
		}
	}
	if slices.Sort(with); len(docs) != 3 || !slices.Equal(with, []string{book, editions[1]}) {
		t.Errorf("%d documents, of which %q have the embedding, want the book and %s", len(docs), with, editions[1])
	}
}

// A new server has books with one edition each, or no books at all, so that no document of
// its index has some of the attributes that a filter names. Everyone still finds what they
// may see.
func TestSearchOfAnIndexOfOneKindDB(t *testing.T) {
	shelf := newBookshelf(t)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := shelf.pool.Exec(t.Context(), sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	add := func(name, kind, library string, age any) string {
		t.Helper()
		id := shelf.id(name)
		exec(`INSERT INTO media_items (content_id, type, title, content_rating_age, advisory_age, custom_tags) VALUES ($1, $2, 'Vellichor Harbour', $3::int, $3::int, CASE WHEN $3::int > 13 THEN '{gore}'::text[] ELSE '{}' END)`, id, kind, age)
		exec(`INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, id, shelf.folders[library])
		return id
	}
	book := func(name, kind, library string, age int) string {
		t.Helper()
		id := add(name, "book", library, nil)
		exec(`INSERT INTO book_editions (edition_content_id, work_content_id, link_source, shown_order) VALUES ($1, $2, 'manual', 1)`, add(name+"-edition", kind, library, age), id)
		return id
	}
	books := []string{book("book-shown", "ebook", "a", 8), book("book-hidden", "audiobook", "b", 17)}
	movies := []string{add("movie-shown", "movie", "a", 8), add("movie-hidden", "movie", "b", 17)}
	contents := map[string][]string{"books": books, "movies": movies, "books and movies": slices.Concat(books, movies), "nothing": nil}
	limits := map[string]AccessFilter{
		"nothing": {}, "a library page": {AllowedLibraryIDs: []int{shelf.folders["a"]}, Viewer: &AccessFilter{}},
		"a library": {AllowedLibraryIDs: []int{shelf.folders["a"]}}, "a disabled library": {DisabledLibraryIDs: []int{shelf.folders["b"]}},
		"a rating": {MaturityLimits: access.MaturityLimits{MaxContentRating: "PG-13"}}, "an advisory age": {MaturityLimits: access.MaturityLimits{MaxAdvisoryAge: 10}},
		"a tag": {MaturityLimits: AccessFilter{}.WithExcludedTags([]string{"gore"})}, "no audiobooks": {ExcludedMediaTypes: []string{"audiobook"}},
	}
	for name, titles := range contents {
		index := newSearchIndexOf(t, shelf.pool, shelf.prefix+strings.ReplaceAll(name, " ", "-"), titles)
		search := index.search(t, index.ids)
		for limit, viewer := range limits {
			for _, scope := range []string{"", "book", "video", "ebook"} {
				var want []string
				for _, id := range titles {
					isBook, hidden := slices.Contains(books, id), strings.HasSuffix(id, "hidden")
					switch {
					case hidden && (limit != "nothing" && (limit != "no audiobooks" || isBook) || scope == "ebook"):
					case scope == "" || scope == "video" && !isBook || (scope == "book" || scope == "ebook") && isBook:
						want = append(want, id)
					}
				}
				page, err := search.Search(t.Context(), CatalogSearchRequest{Query: "vellichor", ItemTypes: MediaScopeItemTypes(scope), Access: viewer, CursorPaging: true, Limit: 10})
				if err != nil {
					t.Fatal(err)
				}
				got := contentIDsFromMediaItems(page.Items)
				slices.Sort(got)
				if slices.Sort(want); page.Provider != SearchProviderMeilisearch || !slices.Equal(got, want) || page.Total != len(want) {
					t.Errorf("of an index of %s, limited by %s in the scope %q, %s found %v, total %d, want %v: %s", name, limit, scope, page.Provider, got, page.Total, want, page.FallbackReason)
				}
			}
		}
	}
}
