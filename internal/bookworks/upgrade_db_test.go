package bookworks

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/recommendations/embeddings"
)

// lonelyShelf is a shelf for a test that runs the whole job. The job also refreshes
// the books of other tests, which would change halfway, so this one does not run
// beside them.
func lonelyShelf(t *testing.T) *shelf {
	t.Helper()
	skipWithoutDatabase(t)
	return openShelf(t)
}

// stoppingSearch stands for the search index. It runs after the first batch, so it
// can stop the server before the second.
type stoppingSearch struct{ stop context.CancelFunc }

func (s stoppingSearch) SyncOutboxBatch(context.Context, catalog.SearchIndexProgressReporter, int) (catalog.CatalogSearchIndexSyncStats, error) {
	s.stop()
	return catalog.CatalogSearchIndexSyncStats{}, nil
}

// A library from before books existed. The job stops halfway and a second run
// finishes it. The books are as old as their editions, so they do not fill
// Recently Added, and nothing is embedded and paid for again.
func TestUpgradeFinishesWhereItStoppedDB(t *testing.T) {
	s := lonelyShelf(t)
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

// The order of a book's editions can change without a scan: here one is matched, gets or
// loses its cover, is chosen or leaves its library. The first describes the book, and the
// others stand in for viewers who may not see it. The job finds the book and refreshes
// it, also when the first stays, and then has nothing left to do.
func TestUpgradeRefreshesBooksWithABetterEditionDB(t *testing.T) {
	s := lonelyShelf(t)
	audiobook := s.add(book{title: "The Long Road", author: "Ada Marsh"})
	ebook := s.add(book{kind: kindEbook, title: "The Long Road", author: "Ada Marsh"})
	later := s.add(book{kind: kindEbook, title: "The Long Road", author: "Ada Marsh"})
	for id, name := range map[string]string{audiobook: "audiobook", ebook: "ebook", later: "later ebook"} {
		s.exec(`UPDATE media_items SET overview = $2 WHERE content_id = $1`, id, name)
	}
	s.ensure(audiobook)
	s.ensure(ebook)
	workID := s.ensure(later)
	upgrade := &Upgrade{Books: s.service, Library: s.library}
	for _, step := range []struct{ change, id, want string }{
		{`SELECT 1 FROM media_items WHERE content_id = $1`, audiobook, "ebook, later ebook, audiobook"},
		{`UPDATE media_items SET poster_path = 'local/a.webp' WHERE content_id = $1`, audiobook, "audiobook, ebook, later ebook"},
		{`UPDATE media_items SET poster_path = 'local/b.webp' WHERE content_id = $1`, later, "later ebook, audiobook, ebook"},
		{`UPDATE media_items SET poster_path = 'local/c.webp' WHERE content_id = $1`, ebook, "ebook, later ebook, audiobook"},
		{`UPDATE media_items SET poster_path = '' WHERE content_id = $1`, later, "ebook, audiobook, later ebook"},
		{`UPDATE media_items SET status = 'matched' WHERE content_id = $1`, audiobook, "audiobook, ebook, later ebook"},
		{`UPDATE book_works SET chosen_edition_id = $1 WHERE work_content_id = (SELECT work_content_id FROM book_editions WHERE edition_content_id = $1)`, later, "later ebook, audiobook, ebook"},
		{`DELETE FROM media_item_libraries WHERE content_id = $1`, later, "audiobook, ebook, later ebook"},
	} {
		order := func() string {
			return s.strings(`SELECT string_agg(e.overview, ', ' ORDER BY be.shown_order) FROM book_editions be JOIN media_items e ON e.content_id = be.edition_content_id WHERE be.work_content_id = $1`, workID)[0]
		}
		s.exec(step.change, step.id)
		if step.want != order() {
			if needed, err := upgrade.Needed(t.Context()); err != nil || !needed {
				t.Fatalf("needed = %v, %v before the order is %s", needed, err, step.want)
			}
		}
		if _, err := upgrade.Run(t.Context(), false, func(int, int) {}); err != nil {
			t.Fatal(err)
		}
		if got := order(); got != step.want {
			t.Fatalf("after %q on %s the order is %s, want %s", step.change, step.id, got, step.want)
		}
		first, _, _ := strings.Cut(step.want, ",")
		if got := s.strings(`SELECT overview FROM media_items WHERE content_id = $1`, workID); !slices.Equal(got, []string{first}) {
			t.Fatalf("after %q on %s the book is described by the %s, want the %s", step.change, step.id, got, first)
		}
		outdated, err := s.service.outdatedSources(t.Context(), 0)
		if err != nil {
			t.Fatal(err)
		}
		if i := slices.IndexFunc(outdated, func(id string) bool { return id == audiobook || id == ebook || id == later }); i >= 0 {
			t.Fatalf("the book of %s is still out of order after the job", outdated[i])
		}
	}
}

// The job tries every edition that is due, however many there are, and says how
// many others still wait.
func TestUpgradeTriesAllThatIsDueDB(t *testing.T) {
	s := lonelyShelf(t)
	s.service.batch = 2
	var due []string
	for i, title := range []string{"Harbor", "Tides", "Lanterns", "Embers", "Coast"} {
		id := s.add(book{title: title, author: "Ada Marsh"})
		wait := "-1 hour"
		if i == 4 {
			wait = "1 hour"
		} else {
			due = append(due, id)
		}
		s.exec(`INSERT INTO book_link_retries (edition_content_id, next_attempt_at) VALUES ($1, now() + $2::interval)`, id, wait)
	}
	result, err := (&Upgrade{Books: s.service, Library: s.library}).Run(t.Context(), false, func(int, int) {})
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range due {
		if s.workOf(id) == "" {
			t.Errorf("edition %s was due and has no book", id)
		}
	}
	if want := (UpgradeResult{Linked: 4, Waiting: 1}); result != want {
		t.Errorf("result = %+v, want %+v", result, want)
	}
}

// A file that comes back unchanged is not processed. The job sees that it shares
// the folder of two others, which the folder tied while it was away.
func TestUpgradeChecksFolderLinksDB(t *testing.T) {
	s := lonelyShelf(t)
	audio := s.add(book{title: "Harbor", author: "Ada Marsh", path: "Harbor/audio.m4b"})
	ebook := s.add(book{kind: kindEbook, title: "Harbor, Illustrated", author: "Ada Marsh", path: "Harbor/harbor.epub"})
	s.ensure(audio)
	s.wantTogether(audio, ebook)
	upgrade := &Upgrade{Books: s.service, Library: s.library}
	run := func() {
		t.Helper()
		if _, err := upgrade.Run(t.Context(), true, func(int, int) {}); err != nil {
			t.Fatal(err)
		}
	}
	run()
	s.wantTogether(audio, ebook)
	third := s.add(book{kind: kindEbook, title: "Embers", author: "Cleo Hart", path: "Embers/embers.epub"})
	s.ensure(third)
	s.exec(`UPDATE media_files SET file_path = replace(file_path, 'Embers/', 'Harbor/') WHERE content_id = $1`, third)
	if needed, err := upgrade.Needed(t.Context()); err != nil || !needed {
		t.Fatalf("needed = %v, %v with a folder that ties two of three books", needed, err)
	}
	if _, err := upgrade.Run(t.Context(), false, func(int, int) {}); err != nil {
		t.Fatal(err)
	}
	s.wantGroups([]string{audio}, []string{ebook}, []string{third})
}

// What a run leaves without a book is counted, also when the failure could not be
// written down for another try.
func TestUpgradeCountsWhatItLeavesDB(t *testing.T) {
	s := lonelyShelf(t)
	s.add(book{title: "Harbor", author: "Ada Marsh"})
	// The edition comes in behind the walk.
	report := func(int, int) {}
	late := lateEdition{add: func() {
		s.exec(`UPDATE media_items SET content_id = '!' || content_id WHERE content_id = $1`, s.add(book{title: "Tides", author: "Bo Lund"}))
	}}
	result, err := (&Upgrade{Books: s.service, Library: s.library, Search: late}).Run(t.Context(), false, report)
	if err != nil {
		t.Fatal(err)
	}
	if want := (UpgradeResult{Linked: 1, Waiting: 1}); result != want {
		t.Errorf("result = %+v, want %+v", result, want)
	}
}

// lateEdition adds an edition the first time that the search index is synced.
type lateEdition struct{ add func() }

func (l lateEdition) SyncOutboxBatch(context.Context, catalog.SearchIndexProgressReporter, int) (catalog.CatalogSearchIndexSyncStats, error) {
	l.add()
	return catalog.CatalogSearchIndexSyncStats{}, nil
}
