package catalog

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/ratingsources"
)

// hideWatchedFixture is a library of three movies, one account with two
// profiles of which only watcher has finished the first movie, and server
// collections over those movies.
type hideWatchedFixture struct {
	pool     *pgxpool.Pool
	repo     *LibraryCollectionRepository
	library  int
	movies   []string
	watcher  AccessFilter
	other    AccessFilter
	resolver *CatalogResolver
}

func newHideWatchedFixture(t *testing.T) hideWatchedFixture {
	t.Helper()
	pool := newBatchEquivTestPool(t)
	ctx := context.Background()
	prefix := fmt.Sprintf("hide-watched-%d", time.Now().UnixNano())
	f := hideWatchedFixture{pool: pool, repo: NewLibraryCollectionRepository(pool)}
	var userID int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('movies', $1, true) RETURNING id`, prefix).Scan(&f.library); err != nil {
		t.Fatalf("seed folder: %v", err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO users (username, role) VALUES ($1, 'user') RETURNING id`, prefix).Scan(&userID); err != nil {
		t.Fatalf("seed user: %v", err)
	}
	t.Cleanup(func() {
		batchEquivExec(t, pool, `DELETE FROM library_collections WHERE slug LIKE $1`, prefix+"%")
		batchEquivExec(t, pool, `DELETE FROM media_items WHERE content_id LIKE $1`, prefix+"%")
		batchEquivExec(t, pool, `DELETE FROM users WHERE id = $1`, userID)
		batchEquivExec(t, pool, `DELETE FROM media_folders WHERE id = $1`, f.library)
	})
	watcher, other := prefix+"-watcher", prefix+"-other"
	batchEquivExec(t, pool, `INSERT INTO user_profiles (id, user_id, name) VALUES ($1, $3, 'watcher'), ($2, $3, 'other')`, watcher, other, userID)
	for i := range 3 {
		id := fmt.Sprintf("%s-movie-%d", prefix, i)
		f.movies = append(f.movies, id)
		batchEquivExec(t, pool, `INSERT INTO media_items (content_id, type, title, status, genres, year) VALUES ($1, 'movie', $1, 'released', '{}', 2000)`, id)
		batchEquivExec(t, pool, `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, id, f.library)
	}
	batchEquivExec(t, pool, `INSERT INTO user_watch_progress (user_id, profile_id, media_item_id, position_seconds, duration_seconds, completed, updated_at) VALUES ($1, $2, $3, 5400, 5400, TRUE, NOW())`,
		userID, watcher, f.movies[0])
	f.watcher = AccessFilter{UserID: userID, ProfileID: watcher}
	f.other = AccessFilter{UserID: userID, ProfileID: other}
	f.resolver = NewCatalogResolver(NewBrowseRepository(pool), NewItemRepository(pool)).
		WithUserStoreProvider(postgresCatalogStateProvider{})
	return f
}

// collections creates a manual and a smart collection holding every movie,
// with hideWatched as given, and reads them back as a listing does.
func (f hideWatchedFixture) collections(t *testing.T, hideWatched bool) []*models.LibraryCollection {
	t.Helper()
	ctx := context.Background()
	definition, err := json.Marshal(QueryDefinition{LibraryIDs: []int{f.library}, MediaScope: "movie"})
	if err != nil {
		t.Fatal(err)
	}
	var out []*models.LibraryCollection
	for _, kind := range []string{"manual", "smart"} {
		input := CreateLibraryCollectionInput{
			LibraryID: f.library, Slug: fmt.Sprintf("%s-%s-%t", f.movies[0], kind, hideWatched), Title: kind,
			CollectionType: kind, Visibility: "visible", HideWatched: hideWatched,
		}
		if kind == "smart" {
			input.QueryDefinition = definition
		}
		c, err := f.repo.Create(ctx, input)
		if err != nil {
			t.Fatal(err)
		}
		if kind == "manual" {
			for pos, id := range f.movies {
				if err := f.repo.AddItem(ctx, c.ID, id, pos); err != nil {
					t.Fatal(err)
				}
			}
		}
		// Smart collections carry a cached count the refresher keeps; a
		// listing reads it.
		batchEquivExec(t, f.pool, `UPDATE library_collections SET item_count_cached = 3 WHERE id = $1`, c.ID)
		read, err := f.repo.GetByID(ctx, c.ID)
		if err != nil {
			t.Fatal(err)
		}
		if read.HideWatched != hideWatched {
			t.Fatalf("%s collection reads hide_watched=%t, want %t", kind, read.HideWatched, hideWatched)
		}
		out = append(out, read)
	}
	return out
}

// A server collection that hides watched titles leaves out, on its page and in
// its card's count, what the viewer's profile has watched, and only that:
// another profile on the same account still sees every member, and so does the
// watcher in the collections listed beside it.
func TestLibraryCollectionHidesViewersWatchedTitlesDB(t *testing.T) {
	f := newHideWatchedFixture(t)
	listed := append(f.collections(t, true), f.collections(t, false)...)
	for name, viewer := range map[string]AccessFilter{"watcher": f.watcher, "other": f.other} {
		counts, err := f.repo.ViewerCollectionCounts(t.Context(), listed, viewer)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range CollectionsShownToViewer(listed, counts) {
			want := f.movies
			if c.HideWatched && name == "watcher" {
				want = f.movies[1:]
			}
			got := f.page(t, c.ID, viewer)
			slices.Sort(got)
			if !slices.Equal(got, want) || c.ItemCount != len(want) {
				t.Errorf("%s, %s collection, hide_watched=%t: page %v and count %d, want %v", name, c.CollectionType, c.HideWatched, got, c.ItemCount, want)
			}
		}
	}
}

// page lists a collection's first catalog page for the viewer.
func (f hideWatchedFixture) page(t *testing.T, id string, viewer AccessFilter) []string {
	t.Helper()
	result, err := f.resolver.Resolve(t.Context(), CatalogRequest{Source: CatalogSourceLibraryCollection, CollectionID: id, CursorPaging: true, Limit: 50}, viewer)
	if err != nil {
		t.Fatal(err)
	}
	return contentIDsOf(result.Items)
}

func contentIDsOf(items []*models.MediaItem) []string {
	var ids []string
	for _, item := range items {
		ids = append(ids, item.ContentID)
	}
	return ids
}

// Hiding watched titles only removes them from a smart collection. A limit
// still picks its members first, so a watched one leaves a gap; matching any
// rule is not a way back in; and the rest keep the order of the date each
// title entered the query's library, which the catalog dates reverse. The
// catalog page, the items page and the Home row build that query apart.
func TestHideWatchedSmartCollectionKeepsItsMembersAndOrderDB(t *testing.T) {
	f := newHideWatchedFixture(t)
	for i, id := range f.movies {
		batchEquivExec(t, f.pool, `UPDATE media_items SET created_at = '2024-01-01'::timestamptz + $2 * interval '1 day' WHERE content_id = $1`, id, i)
		batchEquivExec(t, f.pool, `UPDATE media_item_libraries SET first_seen_at = '2024-01-01'::timestamptz - $2 * interval '1 day' WHERE content_id = $1`, id, i)
	}
	year := func(y int) string {
		return fmt.Sprintf(`{"match":"all","rules":[{"field":"year","op":"is","value":%d}]}`, y)
	}
	for name, tc := range map[string]struct {
		rest string
		want []string
	}{
		"uncapped":  {`"match":"all","groups":[]`, f.movies[1:]},
		"capped":    {`"match":"all","groups":[],"limit":2`, f.movies[1:2]},
		"match any": {`"match":"any","groups":[` + year(2000) + `,` + year(1999) + `]`, f.movies[1:]},
	} {
		t.Run(name, func(t *testing.T) {
			created, err := f.repo.Create(t.Context(), CreateLibraryCollectionInput{
				LibraryID: f.library, Slug: f.movies[0] + "-" + name, Title: name, CollectionType: "smart", Visibility: "visible", HideWatched: true,
				QueryDefinition: json.RawMessage(fmt.Sprintf(`{"media_scope":"movie","library_ids":[%d],"sort":{"field":"added_at","order":"desc"},%s}`, f.library, tc.rest)),
			})
			if err != nil {
				t.Fatal(err)
			}
			c, err := f.repo.GetByID(t.Context(), created.ID)
			if err != nil {
				t.Fatal(err)
			}
			m, err := ResolveLibraryCollectionMembership(c, f.watcher, ratingsources.Selection{})
			if err != nil {
				t.Fatal(err)
			}
			display := LibraryCollectionDisplayFor(c, f.watcher)
			row, _, err := PreviewLiveLibraryCollection(t.Context(), f.pool, m, f.watcher, display, 20)
			if err != nil {
				t.Fatal(err)
			}
			items, err := PreviewLibraryCollectionCursorPage(t.Context(), &QueryExecutor{Pool: f.pool, Scope: "movie"}, m.Query, display, f.watcher, 20, nil)
			if err != nil {
				t.Fatal(err)
			}
			for reader, got := range map[string][]string{"catalog page": f.page(t, c.ID, f.watcher), "Home row": contentIDsOf(row), "items page": contentIDsOf(items.Items)} {
				if !slices.Equal(got, tc.want) {
					t.Errorf("%s = %v, want %v", reader, got, tc.want)
				}
			}
		})
	}
}

// An episode collection that hides watched titles must not be read from
// episode_catalog_entries: a profile that had finished it held up Home for
// over a minute there. Only the SQL shows which relation is read.
func TestHideWatchedEpisodesAvoidTheEntriesQuery(t *testing.T) {
	viewer := AccessFilter{UserID: 1, ProfileID: "p"}
	display := LibraryCollectionDisplayFor(&models.LibraryCollection{HideWatched: true}, viewer)
	sql, _, err := displayedMemberCountQuery("", nil, &QueryDefinition{MediaScope: "episode", LibraryIDs: []int{1}}, display, stripCatalogUserScope(viewer), viewer)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(sql, "episode_catalog_entries") {
		t.Fatalf("a hide-watched episode collection reads episode_catalog_entries:\n%s", sql)
	}
}
