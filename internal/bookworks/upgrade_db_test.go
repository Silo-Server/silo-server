package bookworks

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/recommendations/embeddings"
)

// stoppingSearch stands for the search index. It runs after each batch, so it
// can stop the server between two of them.
type stoppingSearch struct{ stop context.CancelFunc }

func (s stoppingSearch) SyncOutbox(context.Context, catalog.SearchIndexProgressReporter) (catalog.CatalogSearchIndexSyncStats, error) {
	s.stop()
	return catalog.CatalogSearchIndexSyncStats{}, nil
}

// A library from before books existed. The job stops halfway and a second run
// finishes it. The books are as old as their editions, so they do not fill
// Recently Added, and nothing is embedded and paid for again.
func TestUpgradeFinishesWhereItStoppedDB(t *testing.T) {
	s := newShelf(t)
	s.service.batch = 2
	road := s.add(book{title: "The Long Road", author: "Ada Marsh", narrator: "Nell Reed"})
	roadEbook := s.add(book{kind: kindEbook, title: "The Long Road", author: "Ada Marsh"})
	harbor := s.add(book{title: "Harbor", author: "Ada Marsh"})
	lanterns := s.add(book{kind: kindEbook, title: "Lanterns", author: "Ada Marsh"})
	all := []string{road, roadEbook, harbor, lanterns}
	s.exec(`UPDATE media_items SET created_at = '2019-01-01', overview = 'A walk.', content_rating = 'PG' WHERE content_id = ANY($1)`, all)
	s.exec(`UPDATE media_items SET created_at = '2018-01-01' WHERE content_id = $1`, roadEbook)
	s.exec(`UPDATE media_item_libraries SET first_seen_at = '2020-01-01' WHERE content_id = ANY($1)`, all)
	embedding := func(id, text string) {
		s.exec(`INSERT INTO media_item_embeddings (media_item_id, embedding, model, canonical_text)
			VALUES ($1, (SELECT array_agg(0.5) FROM generate_series(1, 3072))::vector, 'test', $2)`, id, text)
	}
	marsh := []models.ItemPerson{{Person: models.Person{Name: "Ada Marsh" + s.tag}, Kind: models.PersonKindAuthor}}
	embedding(harbor, embeddings.BuildEmbeddingText(&models.MediaItem{Type: "audiobook", Title: "Harbor", Overview: "A walk.", ContentRating: "PG", People: marsh}))
	embedding(lanterns, "ebook. An older description. Lanterns")

	// At every point each edition shows itself or its book, never both and never
	// neither.
	wantEachOnce := func() {
		t.Helper()
		wrong := s.strings(`SELECT mi.content_id FROM media_items mi WHERE mi.content_id = ANY($1)
			AND `+catalog.LinkedEditionExclusionWhere("mi")+` = EXISTS (
				SELECT 1 FROM book_editions be JOIN media_item_libraries mil ON mil.content_id = be.work_content_id
				WHERE be.edition_content_id = mi.content_id)`, all)
		if len(wrong) > 0 {
			t.Fatalf("editions %q show twice or not at all", wrong)
		}
	}
	var refreshed []int
	run := func(ctx context.Context, search SearchIndex) error {
		upgrade := &Upgrade{Books: s.service, Library: s.library, Search: search,
			Refresh: func(_ context.Context, library int) {
				if library == s.library { // books of other tests wait for a refresh too
					refreshed = append(refreshed, library)
				}
			}}
		_, err := upgrade.Run(ctx, false, func(int, int) {})
		return err
	}
	ctx, stop := context.WithCancel(t.Context())
	if err := run(ctx, stoppingSearch{stop}); !errors.Is(err, context.Canceled) {
		t.Fatalf("stopped run returned %v", err)
	}
	wantEachOnce()
	if s.workOf(road) == "" || s.workOf(lanterns) != "" {
		t.Fatalf("books of the first and last edition = %q and %q, want the run stopped between them", s.workOf(road), s.workOf(lanterns))
	}
	// A server that dies there leaves a book without its embedding.
	s.ensure(harbor)
	if err := run(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	wantEachOnce()
	s.wantGroups([]string{road, roadEbook}, []string{harbor}, []string{lanterns})
	if !slices.Equal(refreshed, []int{s.library, s.library}) {
		t.Fatalf("refreshed libraries %v, want this one once for each run", refreshed)
	}
	dates := s.strings(`SELECT extract(year FROM w.created_at) || ' ' || extract(year FROM mil.first_seen_at)
		FROM media_items w JOIN media_item_libraries mil USING (content_id)
		WHERE w.type = 'book' AND mil.media_folder_id = $1 ORDER BY 1`, s.library)
	if !slices.Equal(dates, []string{"2018 2020", "2019 2020", "2019 2020"}) {
		t.Fatalf("books are from %q, want the earliest dates of their editions", dates)
	}
	// Only the vector that is of its edition's text now is copied, with the text
	// the embeddings job will compare.
	text := embeddings.BuildEmbeddingText(&models.MediaItem{Type: "book", Title: "Harbor", Overview: "A walk.", People: marsh})
	embedded := s.strings(`SELECT media_item_id || ' ' || model || ' ' || canonical_text FROM media_item_embeddings e
		JOIN media_item_libraries mil ON mil.content_id = e.media_item_id JOIN media_items w ON w.content_id = e.media_item_id
		WHERE w.type = 'book' AND mil.media_folder_id = $1`, s.library)
	if want := []string{fmt.Sprintf("%s test %s", s.workOf(harbor), text)}; !slices.Equal(embedded, want) {
		t.Fatalf("embeddings of books = %q, want %q", embedded, want)
	}
	// A server can stop after the last link and before its copy.
	s.exec(`DELETE FROM media_item_embeddings WHERE media_item_id = $1`, s.workOf(harbor))
	if needed, err := (&Upgrade{Books: s.service, Library: s.library}).Needed(t.Context()); err != nil || !needed {
		t.Fatalf("needed = %v, %v with an embedding that was not copied", needed, err)
	}
}
