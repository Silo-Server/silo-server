package sections

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/catalog/shelftest"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

// bookRow is a row as a page asks for it, and what it shows a viewer.
type bookRow struct {
	name    string
	typ     SectionType
	library string // of the library page, "" for Home
	config  string
	want    func(shelftest.Viewer) []string
}

// Every row shows a book once, in place of its editions, and only to a viewer who
// may see one of its editions. Skips unless SILO_TEST_DATABASE_URL is set.
//
// It takes seconds: each row is read for every pair of limits.
func TestRowsShowBooksOnceDB(t *testing.T) {
	shelf := shelftest.New(t)
	ctx := t.Context()
	// Each title is the only one of its studio, and all are saved to every list
	// by the ID of the edition.
	shelf.Exec(t, `UPDATE media_items SET studios = ARRAY[content_id], release_date = now() WHERE content_id LIKE $1 || '%'`, shelf.Prefix)
	provider := pgstore.NewPostgresProvider(shelf.Pool)
	store, err := provider.ForUser(ctx, shelf.UserID)
	if err != nil {
		t.Fatal(err)
	}
	personal, err := store.CreateCollection(ctx, userstore.CreateCollectionInput{CreatorProfileID: shelf.ProfileID, Name: "Shelf"})
	if err != nil {
		t.Fatal(err)
	}
	server := shelf.ID("collection")
	shelf.Exec(t, `INSERT INTO library_collections (id, library_id, slug, title, collection_type) VALUES ($1, $2, $1, $1, 'manual')`, server, shelf.Libraries["a"])
	for i, id := range shelf.Played() {
		if _, err := store.AddFavorite(ctx, shelf.ProfileID, id); err != nil {
			t.Fatal(err)
		}
		if err := store.AddCollectionItem(ctx, personal.ID, id, i); err != nil {
			t.Fatal(err)
		}
		shelf.Exec(t, `INSERT INTO library_collection_items (collection_id, media_item_id) VALUES ($1, $2) ON CONFLICT DO NOTHING`, server, id)
		// Each edition of a book is played once, and any other title.
		shelf.Exec(t, `INSERT INTO user_watch_history (id, user_id, profile_id, media_item_id, completed) VALUES ($1, $2, $3, $1, true)`, id, shelf.UserID, shelf.ProfileID)
	}
	curated, err := json.Marshal(map[string][]string{"item_ids": shelf.Played()})
	if err != nil {
		t.Fatal(err)
	}

	f := NewFetcher(shelf.Pool)
	f.StoreProvider = provider
	f.CollectionRepo = catalog.NewLibraryCollectionRepository(shelf.Pool)
	titles := func(kinds ...string) func(shelftest.Viewer) []string {
		return func(v shelftest.Viewer) []string { return shelf.Titles(v, kinds...) }
	}
	inA := func(v shelftest.Viewer) []string { return shelf.Titles(v.Within("a")) }
	onlyA := fmt.Sprintf(`{"library_ids":[%d]}`, shelf.Libraries["a"])
	rows := []bookRow{
		{"recently added on Home", SectionRecentlyAdded, "", `{}`, titles()},
		{"recently added movies on Home", SectionRecentlyAdded, "", `{"media_scope":"movie"}`, titles(shelftest.Movie)},
		{"recently added of one library on Home", SectionRecentlyAdded, "", onlyA, inA},
		{"recently added", SectionRecentlyAdded, "a", `{}`, inA},
		{"recently released on Home", SectionRecentlyReleased, "", `{}`, titles()},
		{"recently released", SectionRecentlyReleased, "a", `{}`, inA},
		{"random", SectionRandom, "a", `{}`, inA},
		{"new to library", SectionNewToLibrary, "", `{}`, titles()},
		{"curated list", SectionAdminCuratedList, "", string(curated), titles()},
		{"favorites", SectionFavorites, "", `{}`, titles()},
		{"favorites of one library", SectionFavorites, "a", `{}`, inA},
		{"recently added audiobooks", SectionRecentlyAdded, "", `{"media_scope":"audiobook"}`, titles(shelftest.Audiobook)},
		{"recently added ebooks of a library", SectionRecentlyAdded, "a", `{"media_scope":"ebook"}`, func(v shelftest.Viewer) []string { return shelf.Titles(v.Within("a"), shelftest.Ebook) }},
		{"recently released audiobooks", SectionRecentlyReleased, "a", `{"filter_type":"audiobook"}`, func(v shelftest.Viewer) []string { return shelf.Titles(v.Within("a"), shelftest.Audiobook) }},
		{"random ebooks", SectionRandom, "", `{"media_scope":"ebook"}`, titles(shelftest.Ebook)},
		{"favorite audiobooks", SectionFavorites, "", `{"media_scope":"audiobook"}`, titles(shelftest.Audiobook)},
		{"trending", SectionTrendingOnServer, "", `{}`, titles()},
		{"trending of one library", SectionTrendingOnServer, "a", `{}`, inA},
		{"most watched", SectionMostWatched, "", `{}`, titles()},
		{"what others watched", SectionProfileActivityFeed, "", fmt.Sprintf(`{"profile_id":%q}`, shelf.ProfileID), titles()},
		{"server collection", SectionCollection, "", fmt.Sprintf(`{"library_collection_id":%q}`, server), titles()},
		{"personal collection", SectionCollection, "", fmt.Sprintf(`{"user_collection_id":%q}`, personal.ID), titles()},
	}
	for _, viewer := range shelf.Viewers {
		t.Run(viewer.Name, func(t *testing.T) {
			t.Parallel()
			filter := shelf.Filter(viewer)
			// The page's libraries keep titles of other tests out.
			libraries := narrowLibraryScope([]int{shelf.Libraries["a"], shelf.Libraries["b"]}, filter.AllowedLibraryIDs)
			for _, row := range rows {
				var library *int
				if row.library != "" {
					library = new(shelf.Libraries[row.library])
				}
				items, _, err := f.fetchSection(context.Background(), ResolvedSection{SectionType: row.typ, ItemLimit: MaxItemLimit, Config: json.RawMessage(row.config)},
					library, libraries, shelf.UserID, shelf.ProfileID, filter)
				if err != nil {
					t.Fatalf("%s: %v", row.name, err)
				}
				wantShelfIDs(t, shelf, row.name, sortedContentIDs(items), row.want(viewer))
				if row.typ == SectionMostWatched && len(items) > 0 {
					// The plays of a book's editions add up.
					plays := func(id string) int {
						for book, editions := range shelf.Books {
							if shelf.ID(book) == id {
								return len(editions)
							}
						}
						return 1
					}
					if !slices.IsSortedFunc(items, func(a, b *models.MediaItem) int { return plays(b.ContentID) - plays(a.ContentID) }) {
						t.Errorf("most watched = %q, want the books with two played editions first", contentIDs(items))
					}
				}
			}
			studios, err := f.topStudioCandidates(context.Background(), nil, libraries, filter)
			if err != nil {
				t.Fatal(err)
			}
			slices.Sort(studios)
			wantShelfIDs(t, shelf, "studios", studios, shelf.Titles(viewer, shelftest.Movie, shelftest.Series))
		})
	}
}

// The newest books come first and the undated last, read in that order from an index:
// a library's row does not sort all its books, also in a plan made for any viewer.
func TestReleasedBooksComeInTheirIndexOrderDB(t *testing.T) {
	shelf := shelftest.New(t)
	ctx := t.Context()
	want := shelf.Titles(shelf.Viewers[0].Within("a"), shelftest.Audiobook)
	if len(want) < 3 {
		t.Fatalf("only %d audiobooks to order", len(want))
	}
	for i, id := range want[:len(want)-2] {
		shelf.Exec(t, `UPDATE media_items SET release_date = date '2020-01-01' - $2::int WHERE content_id = $1`, id, i/2)
	}
	row := ResolvedSection{SectionType: SectionRecentlyReleased, ItemLimit: 20, Config: json.RawMessage(`{"media_scope":"audiobook"}`)}
	library, filter := shelf.Libraries["a"], shelf.Filter(shelf.Viewers[0])
	items, _, err := NewFetcher(shelf.Pool).fetchSection(ctx, row, &library, nil, shelf.UserID, shelf.ProfileID, filter)
	if err != nil || !slices.Equal(contentIDs(items), want) {
		t.Errorf("released audiobooks = %q, %v; want %q", contentIDs(items), err, want)
	}

	query, _ := buildRecentlyReleasedQuery(row, &library, nil, catalog.AccessFilter{})
	conn, err := shelf.Pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	// The tables of a test are small enough to scan and sort whole.
	results, err := conn.Conn().PgConn().Exec(ctx, "BEGIN; SET LOCAL enable_seqscan = off; SET LOCAL enable_bitmapscan = off; SET LOCAL enable_sort = off; EXPLAIN (GENERIC_PLAN) "+query+"; ROLLBACK").ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	var plan strings.Builder
	sorted := false
	for _, result := range results {
		for _, line := range result.Rows {
			plan.Write(line[0])
			plan.WriteByte('\n')
			sorted = sorted || strings.Contains(string(line[0]), "Sort Key") && strings.Contains(string(line[0]), "release_date")
		}
	}
	if sorted || !strings.Contains(plan.String(), "idx_media_items_book_release_date") {
		t.Errorf("the row is not read in the order of its index:\n%s", plan.String())
	}
}

// wantShelfIDs compares IDs in order, and names those that differ.
func wantShelfIDs(t *testing.T, shelf *shelftest.Shelf, read string, got, want []string) {
	t.Helper()
	if slices.Equal(got, want) {
		return
	}
	for _, id := range slices.Compact(slices.Sorted(slices.Values(slices.Concat(got, want)))) {
		if shown, may := slices.Contains(got, id), slices.Contains(want, id); shown != may {
			t.Errorf("%s: %s shown = %v, want %v", read, strings.TrimPrefix(id, shelf.Prefix+"-"), shown, may)
		}
	}
	if !t.Failed() {
		t.Errorf("%s = %q, want %q", read, got, want)
	}
}

// The page of a library limits what a row lists, and not how a viewer is shown a book:
// without limits of their own they get its next one in the series that the book is stored
// with, and with them only when the edition they are shown is in that series.
func TestNextInSeriesOnALibraryPageDB(t *testing.T) {
	shelf := shelftest.New(t)
	const name = "rating or library" // A recording in library a, which describes it, and an ebook in b.
	shelf.DescribeBy(t, name, 0)
	for _, placed := range []struct {
		id, table, series string
		index             int
	}{
		{shelf.ID("loose fine"), "audiobook_series", "Saga", 1}, {shelf.ID(name), "book_series", "Saga", 2},
		{shelf.Edition(name, 0), "audiobook_series", "Saga", 2}, {shelf.Edition(name, 1), "ebook_series", "Another", 3},
	} {
		shelf.Exec(t, `INSERT INTO `+placed.table+` (content_id, series_name, series_index) VALUES ($1, $2, $3)`, placed.id, shelf.Prefix+placed.series, placed.index)
	}
	shelf.Exec(t, `INSERT INTO media_files (content_id, media_folder_id, file_path) VALUES ($1, $2, $1)`, shelf.Edition(name, 1), shelf.Libraries["b"])
	shelf.Exec(t, `INSERT INTO user_watch_progress (user_id, profile_id, media_item_id, position_seconds, duration_seconds, completed, updated_at) VALUES ($1, $2, $3, 0, 600, true, now())`,
		shelf.UserID, shelf.ProfileID, shelf.ID("loose fine"))

	f := NewFetcher(shelf.Pool)
	f.AudiobookNextRepo = catalog.NewAudiobookNextRepository(shelf.Pool)
	library := shelf.Libraries["b"]
	for limit, want := range map[string]string{"without limits": shelf.ID(name) + ` ["Book 2"]`, "limited to the library": ""} {
		viewer := catalog.AccessFilter{UserID: shelf.UserID, ProfileID: shelf.ProfileID}
		if want == "" {
			viewer.AllowedLibraryIDs = []int{library}
		}
		row, err := f.fetchNextInSeriesSection(t.Context(), ResolvedSection{}, &library, nil, shelf.UserID, shelf.ProfileID, viewer)
		if err != nil {
			t.Fatal(err)
		}
		got := ""
		for _, item := range row.Items {
			got += fmt.Sprintf("%s %q", item.ContentID, row.ItemMeta[item.ContentID].Badges)
		}
		if got != want {
			t.Errorf("%s, the row on the page has %q, want %q", limit, got, want)
		}
	}
}
