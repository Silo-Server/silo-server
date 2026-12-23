package catalog

import (
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// producerSkipFixture is a movie in one library and an episode in one library,
// inside a transaction the test rolls back, with the provider setting at
// meilisearch so the capture triggers and the repository enqueue are on.
type producerSkipFixture struct {
	t      *testing.T
	tx     pgx.Tx
	prefix string
	items  *ItemRepository

	otherLibrary, seriesLibrary int
}

func newProducerSkipFixture(t *testing.T) *producerSkipFixture {
	t.Helper()
	pool := searchOptimizationPool(t, nil)
	tx, err := pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback(t.Context()) })
	fx := &producerSkipFixture{
		t:      t,
		tx:     tx,
		prefix: fmt.Sprintf("skip%d-", time.Now().UnixNano()),
		items:  NewItemRepository(pool).WithActiveSearchProvider(SearchProviderMeilisearch),
	}
	fx.exec(`INSERT INTO server_settings (key, value) VALUES ('catalog.search.provider', 'meilisearch')
		ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value`)
	fx.exec(`INSERT INTO media_items (content_id, type, title) VALUES ($1, 'movie', 'Movie'), ($2, 'series', 'Series')`,
		fx.id("M"), fx.id("S"))
	var movieLibrary int
	for n, row := range []struct {
		kind string
		id   *int
	}{{"movie", &movieLibrary}, {"movie", &fx.otherLibrary}, {"series", &fx.seriesLibrary}} {
		if err := tx.QueryRow(t.Context(),
			`INSERT INTO media_folders (type, name, enabled) VALUES ($1, $2, true) RETURNING id`,
			row.kind, fmt.Sprintf("%s%s-%d", fx.prefix, row.kind, n)).Scan(row.id); err != nil {
			t.Fatal(err)
		}
	}
	fx.exec(`INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, fx.id("M"), movieLibrary)
	fx.exec(`INSERT INTO episodes (content_id, series_id, season_number, episode_number, title, overview)
		VALUES ($1, $2, 1, 1, 'Pilot', 'First overview')`, fx.id("E"), fx.id("S"))
	fx.exec(`INSERT INTO episode_libraries (episode_id, media_folder_id) VALUES ($1, $2)`, fx.id("E"), fx.seriesLibrary)
	// The inserts above queued their own events; the cases look at what an update adds.
	fx.exec(`DELETE FROM catalog_search_index_events WHERE starts_with(content_id, $1)`, fx.prefix)
	return fx
}

func (fx *producerSkipFixture) id(name string) string { return fx.prefix + name }

func (fx *producerSkipFixture) exec(sql string, args ...any) {
	fx.t.Helper()
	if _, err := fx.tx.Exec(fx.t.Context(), sql, args...); err != nil {
		fx.t.Fatalf("%s: %v", sql, err)
	}
}

// events returns the content IDs of the events queued since the last call,
// without the prefix, and forgets them.
func (fx *producerSkipFixture) events() []string {
	fx.t.Helper()
	rows, err := fx.tx.Query(fx.t.Context(), `
		DELETE FROM catalog_search_index_events
		WHERE starts_with(content_id, $1)
		RETURNING substr(content_id, length($1) + 1) AS name`, fx.prefix)
	if err != nil {
		fx.t.Fatal(err)
	}
	names, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		fx.t.Fatal(err)
	}
	return names
}

func (fx *producerSkipFixture) requireEvents(what string, want ...string) {
	fx.t.Helper()
	got := fx.events()
	if len(got) != len(want) || (len(want) == 1 && got[0] != want[0]) {
		fx.t.Errorf("%s queued events for %v, want %v", what, got, want)
	}
}

// A write the search document cannot see queues no event, and a write it can
// see queues one.
func TestSearchProducersQueueEventsOnlyForWhatTheDocumentReadsDB(t *testing.T) {
	fx := newProducerSkipFixture(t)
	ctx := t.Context()

	t.Run("library links", func(t *testing.T) {
		fx.exec(`UPDATE media_item_libraries SET first_seen_at = first_seen_at + interval '1 hour' WHERE content_id = $1`, fx.id("M"))
		fx.requireEvents("a movie link's first_seen_at update")
		fx.exec(`UPDATE episode_libraries SET first_seen_at = first_seen_at + interval '1 hour' WHERE episode_id = $1`, fx.id("E"))
		fx.requireEvents("an episode link's first_seen_at update")

		fx.exec(`UPDATE media_item_libraries SET media_folder_id = $2 WHERE content_id = $1`, fx.id("M"), fx.otherLibrary)
		fx.requireEvents("moving a movie to another library", "M")
	})

	t.Run("episode columns", func(t *testing.T) {
		fx.exec(`UPDATE episodes SET overview = 'Second overview', overview_language = 'fr', runtime = 42, updated_at = now() WHERE content_id = $1`, fx.id("E"))
		fx.requireEvents("an episode overview and runtime update")
		fx.exec(`UPDATE episodes SET title = 'Pilot, retitled' WHERE content_id = $1`, fx.id("E"))
		fx.requireEvents("an episode title update", "E")
	})

	t.Run("item metadata edits", func(t *testing.T) {
		poster := "/posters/m.jpg"
		locked := []int{1}
		if err := fx.items.UpdateMetadataTx(ctx, fx.tx, fx.id("M"), &MetadataUpdate{
			Clear: []string{}, PosterPath: &poster, LockedFields: &locked,
		}); err != nil {
			t.Fatal(err)
		}
		fx.requireEvents("an artwork and locked-fields edit")

		title := "Movie, renamed"
		if err := fx.items.UpdateMetadataTx(ctx, fx.tx, fx.id("M"), &MetadataUpdate{Title: &title}); err != nil {
			t.Fatal(err)
		}
		fx.requireEvents("a title edit", "M")

		if err := fx.items.UpdateMetadataTx(ctx, fx.tx, fx.id("M"), &MetadataUpdate{Clear: []string{"rating_imdb"}}); err != nil {
			t.Fatal(err)
		}
		fx.requireEvents("clearing a rating", "M")
	})
}
