package audiobooks

import (
	"context"
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/database"
	"github.com/Silo-Server/silo-server/internal/recommendations"
)

// Books have the embeddings, and Audiobookshelf knows recordings: the titles
// similar to one recording are the recordings of the books nearest to its book.
func TestSimilarAudiobooksAreRecordingsDB(t *testing.T) {
	f := newProgressFixture(t)
	ctx := t.Context()
	pool, err := database.NewPool(ctx, config.DatabaseConfig{URL: f.pool.Config().ConnString()}) // with the vector types
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.ClosePool(pool) })
	recs := recommendations.NewRepo(pool)
	var library int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('books', $1, true) RETURNING id`, f.unique).Scan(&library); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = f.pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = $1`, library) })
	add := func(name, kind string, distance float32) string {
		t.Helper()
		id := f.unique + "-" + name
		if _, err := pool.Exec(ctx, `INSERT INTO media_items (content_id, type, title, status) VALUES ($1, $2, $1, 'matched')`, id, kind); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, id, library); err != nil {
			t.Fatal(err)
		}
		if distance >= 0 {
			vector := make([]float32, recommendations.CanonicalEmbeddingDimensions)
			vector[2800], vector[2801] = 1, distance
			if err := recs.UpsertEmbedding(ctx, id, vector, "test-model", id); err != nil {
				t.Fatal(err)
			}
		}
		return id
	}
	link := func(book string, editions ...string) {
		t.Helper()
		for i, edition := range editions {
			if _, err := pool.Exec(ctx, `INSERT INTO book_editions (edition_content_id, work_content_id, link_source, shown_order) VALUES ($1, $2, 'manual', $3)`, edition, book, i+1); err != nil {
				t.Fatal(err)
			}
		}
	}
	const none = -1
	source, other := add("source", "audiobook", none), add("source-other", "audiobook", none)
	link(add("source-book", "book", 0), source, other)
	first, second := add("near-1", "audiobook", none), add("near-2", "audiobook", none)
	link(add("near-book", "book", 0.1), first, add("near-ebook", "ebook", none), second)
	link(add("only-ebook-book", "book", 0.2), add("only-ebook", "ebook", none))
	unlinked := add("unlinked", "audiobook", 0.3)

	similar := &ABSRecommender{Pool: pool, Recs: recs}
	check := func(id string, access catalog.AccessFilter, want ...string) {
		t.Helper()
		got, err := similar.Similar(ctx, id, 3, access)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(got, want) {
			t.Errorf("similar to %s = %q, want %q", id, got, want)
		}
	}
	check(source, catalog.AccessFilter{}, first, second, unlinked)
	check(other, catalog.AccessFilter{}, first, second, unlinked)

	// The embedding of a book is made of its first edition. Whoever may not see that one
	// gets the book in no list, and a list by genres for the other recordings of it.
	limited := catalog.AccessFilter{MaturityLimits: access.MaturityLimits{MaxAdvisoryAge: 10}}
	change := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	change(`UPDATE media_items SET advisory_age = 16 WHERE content_id = $1`, first)
	check(other, limited, unlinked)
	change(`UPDATE media_items SET advisory_age = 16 WHERE content_id = $1`, source)
	alike := add("alike", "audiobook", none)
	change(`UPDATE media_items SET genres = ARRAY[$1] WHERE content_id = ANY($2)`, f.unique+" genre", []string{other, alike})
	check(other, limited, alike)
	check(other, catalog.AccessFilter{}, first, second, unlinked)
}
