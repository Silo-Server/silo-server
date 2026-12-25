package catalog

import (
	"slices"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

// SetFewBooks has pages and counts of books take a few books for many, until the test
// ends, so that a small shelf reads them in both ways.
func SetFewBooks(near, many int, cleanup func(func())) {
	oldNear, oldMany := nearBooks, manyEditions
	nearBooks, manyEditions = near, many
	cleanup(func() { nearBooks, manyEditions = oldNear, oldMany })
}

// SearchIndexOf is a search with Meilisearch over an index of the items ids. Without
// SILO_TEST_MEILISEARCH_URL a stand-in finds those whose document has every word.
func SearchIndexOf(t *testing.T, pool *pgxpool.Pool, name string, ids []string) CatalogSearchProvider {
	t.Helper()
	index := newSearchIndexOf(t, pool, name, ids)
	docs, err := (&CatalogSearchIndexer{pool: pool}).LoadDocumentsByIDs(t.Context(), ids, nil, DefaultMeilisearchEmbedder, false, false)
	if err != nil {
		t.Fatal(err)
	}
	texts := make(map[string]searchTokens, len(docs))
	for _, doc := range docs {
		texts[doc.ContentID] = textTokens(slices.Concat([]string{doc.Title, doc.SortTitle, doc.OriginalTitle}, doc.Aliases, doc.TitleVariants, doc.Genres, doc.People))
	}
	index.everything = true
	index.finds = func(id, query string) bool {
		return !slices.ContainsFunc(searchTerms(query), func(term []rune) bool { return !texts[id].have(term) })
	}
	return index.search(t, ids)
}
