package jellycompat

import (
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/catalog/shelftest"
)

// Jellyfin clients get no book and no edition from a read by ID or a collection,
// whoever asks. Skips unless SILO_TEST_DATABASE_URL is set.
func TestCompatReadsHideBooksDB(t *testing.T) {
	shelf := shelftest.New(t)
	for _, viewer := range shelf.Viewers {
		want := shelf.Titles(viewer, shelftest.Movie, shelftest.Series)
		for name, read := range map[string]catalog.ItemRead{"items": {ByKey: true}, "collection": {Listed: true, ByKey: true}} {
			conditions, args, argIdx := []string{"mi.content_id LIKE $1 || '%'"}, []any{shelf.Prefix}, 2
			if !applyCompatAccess("mi", read, withCompatAccessExclusions(shelf.Filter(viewer)), nil, &conditions, &args, &argIdx) {
				if len(want) > 0 {
					t.Errorf("%s, %s: nothing, want %q", viewer.Name, name, want)
				}
				continue
			}
			rows, err := shelf.Pool.Query(t.Context(), `SELECT mi.content_id FROM media_items mi WHERE `+strings.Join(conditions, " AND ")+` ORDER BY 1`, args...)
			if err != nil {
				t.Fatal(err)
			}
			got, err := pgx.CollectRows(rows, pgx.RowTo[string])
			if err != nil || !slices.Equal(got, want) {
				t.Errorf("%s, %s: %q, %v; want %q", viewer.Name, name, got, err, want)
			}
		}
	}
}
