package catalog

import (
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

// SearchIndexOf is a search with Meilisearch over an index of the titles
// (newSearchIndexOf).
func SearchIndexOf(t *testing.T, pool *pgxpool.Pool, name string, titles []string) CatalogSearchProvider {
	t.Helper()
	index := newSearchIndexOf(t, pool, name, titles)
	return index.search(t, index.ids)
}
