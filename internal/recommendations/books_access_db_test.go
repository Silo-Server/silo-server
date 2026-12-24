package recommendations

import (
	"maps"
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/catalog/shelftest"
	"github.com/Silo-Server/silo-server/internal/config"
)

// The IDs a recommendation row keeps include a book when the viewer may see one
// of its editions. Skips unless SILO_TEST_DATABASE_URL is set.
func TestRecommendedBooksNeedAVisibleEditionDB(t *testing.T) {
	shelf := shelftest.New(t)
	ids := shelf.Played()
	for book := range shelf.Books {
		ids = append(ids, shelf.ID(book))
	}
	repo := NewRepo(shelf.Pool)
	for _, viewer := range shelf.Viewers {
		kept, err := repo.FilterAccessibleItemIDs(t.Context(), ids, shelf.Filter(viewer))
		if err != nil {
			t.Fatal(err)
		}
		want := slices.Concat(shelf.Titles(viewer), shelf.Editions(viewer, shelftest.Audiobook), shelf.Editions(viewer, shelftest.Ebook))
		slices.Sort(want)
		want = slices.Compact(want)
		// A title in no library passes this read by ID, which rows apply later.
		got := slices.DeleteFunc(slices.Sorted(maps.Keys(kept)), func(id string) bool { return slices.Contains(shelf.InNoLibrary(), id) })
		if !slices.Equal(got, want) {
			t.Errorf("%s keeps\n%q\nwant\n%q", viewer.Name, got, want)
		}
	}
}

// What a profile hears and reads counts for the book, once however many editions
// it used, and an edition's similar titles are those of its book: each book once,
// and only when the viewer may see one of its editions.
func TestRecommendationsCountBooksDB(t *testing.T) {
	shelf := shelftest.New(t)
	ctx := t.Context()
	pool := newEngineTestPool(t)
	repo := NewRepo(pool)
	book, heard, read := shelf.ID("fine"), shelf.Edition("fine", 0), shelf.Edition("fine", 1)
	loose := shelf.ID("loose fine")
	shelf.Exec(t, `INSERT INTO user_watch_progress (user_id, profile_id, media_item_id, position_seconds, duration_seconds, completed, updated_at)
		SELECT $1, $2, id, 100, 100, true, now() FROM unnest($3::text[]) AS id`, shelf.UserID, shelf.ProfileID, []string{heard, loose})
	shelf.Exec(t, `WITH file AS (INSERT INTO media_files (content_id, media_folder_id, file_path) VALUES ($3, $4, $3) RETURNING id)
		INSERT INTO ebook_reader_progress (user_id, profile_id, content_id, file_id, location, progress) SELECT $1, $2, $3, id, 'end', 1 FROM file`,
		shelf.UserID, shelf.ProfileID, read, shelf.Libraries["a"])

	watched, err := repo.GetWatchedItemIDs(ctx, shelf.UserID, shelf.ProfileID)
	if err != nil {
		t.Fatal(err)
	}
	if slices.Sort(watched); !slices.Equal(watched, []string{book, loose}) {
		t.Errorf("watched = %q, want the book and the audiobook without one", watched)
	}
	watchers, err := repo.GetItemWatchers(ctx, 1, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(watchers[book]) != 1 || len(watchers[heard]) != 0 || len(watchers[read]) != 0 {
		t.Errorf("watchers of the book %q and of its editions %q and %q, want one of the book", watchers[book], watchers[heard], watchers[read])
	}
	ids := []string{heard, read, book, loose, shelf.ID("movie fine")}
	refs, err := repo.ResolveCanonicalContentRefs(ctx, ids)
	if err != nil {
		t.Fatal(err)
	}
	canonical, err := repo.ResolveCanonicalItemIDs(ctx, ids)
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range []canonicalContentRef{
		{Kind: canonicalKindBook, CanonicalID: book}, {Kind: canonicalKindBook, CanonicalID: book}, {Kind: canonicalKindBook, CanonicalID: book},
		{Kind: canonicalKindBook, CanonicalID: loose}, {Kind: canonicalKindMovie, CanonicalID: ids[4]},
	} {
		if refs[ids[i]] != want || canonical[ids[i]] != want.CanonicalID {
			t.Errorf("%s counts for %+v and %s, want %+v", ids[i], refs[ids[i]], canonical[ids[i]], want)
		}
	}
	// A book gets its embedding after its editions were used.
	if marked, err := repo.MarkProfilesStaleForItems(ctx, []string{book}); err != nil || marked != 1 {
		t.Errorf("%d profiles marked for the book, %v; want the one that used its editions", marked, err)
	}

	const axis = 2700
	for name := range shelf.Books {
		if err := repo.UpsertEmbedding(ctx, shelf.ID(name), axisVector(axis, nil), "test-model", name); err != nil {
			t.Fatal(err)
		}
	}
	// An edition that had an embedding before it had a book keeps it.
	for _, id := range append(shelf.Played(), shelf.ID("movie fine")) {
		if err := repo.UpsertEmbedding(ctx, id, axisVector(axis, nil), "test-model", id); err != nil {
			t.Fatal(err)
		}
	}
	engine := NewEngine(pool, catalog.NewRatingsRepo(pool), catalog.NewItemRepository(pool), nil, nil, config.RecommendationsConfig{DiversityLambda: 1})
	for _, viewer := range shelf.Viewers {
		want := slices.DeleteFunc(shelf.Titles(viewer, shelftest.Audiobook, shelftest.Ebook), func(id string) bool { return id == book })
		for _, id := range []string{book, heard} {
			similar, err := engine.SimilarItems(ctx, shelf.UserID, shelf.ProfileID, id, 50, shelf.Filter(viewer))
			if err != nil {
				t.Fatal(err)
			}
			// A title in no library passes a read by ID, as for movies.
			got := slices.DeleteFunc(prefixed(similar, shelf.Prefix), func(id string) bool { return slices.Contains(shelf.InNoLibrary(), id) })
			if slices.Sort(got); !slices.Equal(got, want) {
				t.Errorf("%s: similar to %s\n%q\nwant\n%q", viewer.Name, id, got, want)
			}
		}
	}
}
