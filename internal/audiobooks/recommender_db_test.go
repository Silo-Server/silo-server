package audiobooks

import (
	"slices"
	"testing"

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
	add := func(name, kind string, distance float32) string {
		t.Helper()
		id := f.unique + "-" + name
		if _, err := pool.Exec(ctx, `INSERT INTO media_items (content_id, type, title, status) VALUES ($1, $2, $1, 'matched')`, id, kind); err != nil {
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
		for _, edition := range editions {
			if _, err := pool.Exec(ctx, `INSERT INTO book_editions (edition_content_id, work_content_id, link_source) VALUES ($1, $2, 'manual')`, edition, book); err != nil {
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
	for _, id := range []string{source, other} {
		got, err := similar.Similar(ctx, id, 3)
		if err != nil {
			t.Fatal(err)
		}
		if want := []string{first, second, unlinked}; !slices.Equal(got, want) {
			t.Errorf("similar to %s = %q, want %q", id, got, want)
		}
	}
}
