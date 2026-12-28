package recommendations

import (
	"context"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/catalog/shelftest"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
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
	if len(watchers.Books[book]) != 1 || len(watchers.Books[heard]) != 0 || len(watchers.Books[read]) != 0 || len(watchers.Titles[book]) != 0 {
		t.Errorf("watchers of the book %q and of its editions %q and %q, want one of the book", watchers.Books[book], watchers.Books[heard], watchers.Books[read])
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
	// The embedding of a book is made of its first edition.
	var watchedToo []CowatchPair
	for name := range shelf.Books {
		shelf.DescribeBy(t, name, 0)
		watchedToo = append(watchedToo, CowatchPair{SimilarItemID: shelf.ID(name), JaccardScore: 1})
	}
	for _, viewer := range shelf.Viewers {
		filter, tells := shelf.Filter(viewer), func(name string) bool {
			return !shelf.Filter(viewer).NarrowsCatalog() || viewer.Sees(shelf.Books[name][0])
		}
		want := slices.DeleteFunc(shelf.Titles(viewer, shelftest.Audiobook, shelftest.Ebook), func(id string) bool { return id == book })
		for name := range shelf.Books {
			if !tells(name) {
				want = slices.DeleteFunc(want, func(id string) bool { return id == shelf.ID(name) })
			}
		}
		if !tells("fine") {
			want = []string{}
		}
		neighbors, err := engine.cowatchScores(ctx, watchedToo, filter, similarMediaTypes(shelftest.Book))
		if err != nil {
			t.Fatal(err)
		}
		for name := range shelf.Books {
			if _, listed := neighbors[shelf.ID(name)]; listed && !tells(name) && !slices.Contains(shelf.InNoLibrary(), shelf.ID(name)) {
				t.Errorf("%s: co-watch brings %s, whose first edition is hidden", viewer.Name, name)
			}
		}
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

// Books take no places from movies in what the co-watch matrix is made of: neither
// among the titles a watcher counts with nor among a movie's neighbors.
func TestBooksTakeNoPlacesFromMoviesDB(t *testing.T) {
	shelf := shelftest.New(t)
	ctx := t.Context()
	movies := []string{shelf.ID("movie fine"), shelf.ID("movie adult")}
	books := []string{shelf.Edition("fine", 0), shelf.ID("loose fine")}
	const watchers = `SELECT u.id FROM users u WHERE u.username LIKE $1 || '-watcher%'`
	shelf.Exec(t, `INSERT INTO users (username, role) SELECT $1 || '-watcher' || g, 'user' FROM generate_series(1, 3) g`, shelf.Prefix)
	t.Cleanup(func() {
		_, _ = shelf.Pool.Exec(context.Background(), `DELETE FROM users WHERE username LIKE $1 || '-watcher%'`, shelf.Prefix)
	})
	shelf.Exec(t, `INSERT INTO user_profiles (user_id, id, name) SELECT u.id, 'p', 'P' FROM (`+watchers+`) u`, shelf.Prefix)
	// Each heard both books after watching the movies, and a fourth saw one movie, so
	// that the books are closer to a movie than the other movie is.
	shelf.Exec(t, `INSERT INTO user_watch_progress (user_id, profile_id, media_item_id, position_seconds, duration_seconds, completed, updated_at)
		SELECT u.id, 'p', item, 0, 600, true, now() - CASE WHEN item = ANY($3) THEN interval '1 hour' ELSE interval '0' END
		FROM (`+watchers+`) u CROSS JOIN unnest($2::text[] || $3::text[]) AS item`, shelf.Prefix, books, movies)
	shelf.Exec(t, `INSERT INTO user_watch_progress (user_id, profile_id, media_item_id, position_seconds, duration_seconds, completed) VALUES ($1, $2, $3, 0, 600, true)`,
		shelf.UserID, shelf.ProfileID, movies[1])

	found, err := NewRepo(shelf.Pool).GetItemWatchers(ctx, 3, 2)
	if err != nil {
		t.Fatal(err)
	}
	pairs, err := cowatchPairs(ctx, found, 3, 3, 1)
	if err != nil {
		t.Fatal(err)
	}
	neighbor := map[string]string{}
	for _, pair := range pairs {
		neighbor[pair.ItemID] = pair.SimilarItemID
	}
	for id, want := range map[string]string{movies[0]: movies[1], movies[1]: movies[0], shelf.ID("fine"): books[1], books[1]: shelf.ID("fine")} {
		if neighbor[id] != want {
			t.Errorf("the neighbor of %s is %q, want %s", id, neighbor[id], want)
		}
	}
}

// A book that is described by an edition which the profile may not see does not shape
// its taste, nor what the taste is measured against. A book it may see does, with the
// genres of the edition it used, unless the profile has limits.
func TestTasteRestsOnNoHiddenEditionDB(t *testing.T) {
	shelf := shelftest.New(t)
	ctx := t.Context()
	pool := newEngineTestPool(t)
	const name = "rating or library"
	book, first, second := shelf.ID(name), shelf.Edition(name, 0), shelf.Edition(name, 1)
	shelf.DescribeBy(t, name, 0)
	shelf.Exec(t, `UPDATE media_items SET genres = CASE content_id WHEN $1 THEN '{Second}'::text[] ELSE '{First}' END WHERE content_id = ANY($2)`, second, []string{book, first, second})
	ratings := catalog.NewRatingsRepo(pool)
	engine := NewEngine(pool, ratings, catalog.NewItemRepository(pool), catalog.NewPersonRepository(pool), pgstore.NewPostgresProvider(pool), config.RecommendationsConfig{})
	if err := engine.repo.UpsertEmbedding(ctx, book, axisVector(2700, nil), "test-model", book); err != nil {
		t.Fatal(err)
	}
	if err := ratings.Set(ctx, shelf.UserID, shelf.ProfileID, second, 10); err != nil {
		t.Fatal(err)
	}
	shelf.Exec(t, `INSERT INTO user_watch_progress (user_id, profile_id, media_item_id, position_seconds, duration_seconds, completed, updated_at)
		VALUES ($1, $2, $3, 0, 600, true, now())`, shelf.UserID, shelf.ProfileID, first)
	for _, viewer := range []struct {
		name, library string
		genres        []string
	}{{"without limits", "", []string{"First"}}, {"who may see the first edition", "a", []string{"First"}}, {"who may not", "b", nil}} {
		filter := catalog.AccessFilter{UserID: shelf.UserID, ProfileID: shelf.ProfileID}
		if viewer.library != "" {
			filter.AllowedLibraryIDs = []int{shelf.Libraries[viewer.library]}
		}
		if err := engine.WithScopeResolver(oneScope(filter.AllowedLibraryIDs)).RefreshTasteProfile(ctx, shelf.UserID, shelf.ProfileID); err != nil {
			t.Fatal(err)
		}
		summary, err := engine.GetTasteProfileSummary(ctx, shelf.UserID, shelf.ProfileID, filter)
		if err != nil {
			t.Fatal(err)
		}
		turnedAway, err := buildAversion(ctx, engine.repo, nil, []datedTitle{{book, time.Now()}}, time.Now(), 180, filter)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(summary.TopGenres, viewer.genres) || turnedAway.empty() != (viewer.genres == nil) {
			t.Errorf("a profile %s has the genres %q, and %+v to rank against; want the genres %q", viewer.name, summary.TopGenres, turnedAway, viewer.genres)
		}
	}
}

// oneScope is access to the given libraries alone, nil for all.
type oneScope []int

func (libraries oneScope) Resolve(context.Context, access.ResolveInput) (access.Scope, error) {
	return access.Scope{AllowedLibraryIDs: libraries}, nil
}
