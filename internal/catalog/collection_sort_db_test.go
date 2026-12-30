package catalog

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/models"
)

// These tests run the default-sort / saved-override flow against a real
// Postgres: real SQL ordering through the query executor, and a real
// PostgresUserStore writing the override row. They cover the reported
// behavior end to end — a collection's creator picks a default order, a viewer
// re-sorts, and the viewer's choice survives a fresh read.
//
// Set SILO_TEST_DATABASE_URL to a migrated database to run them.

func collectionSortTestPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect test database: %v", err)
	}
	t.Cleanup(pool.Close)
	var tableName *string
	if err := pool.QueryRow(ctx, `SELECT to_regclass('public.user_collection_sort_preferences')::text`).Scan(&tableName); err != nil {
		t.Fatalf("check user_collection_sort_preferences table: %v", err)
	}
	if tableName == nil || *tableName == "" {
		t.Skip("test database has not applied the collection sort preference migration")
	}
	return pool
}

// seedSortableItem inserts one sortable item. Callers choose title/year pairs
// that make a title sort and a year sort disagree, so an order assertion cannot
// pass by coincidence.
func seedSortableItem(t *testing.T, pool *pgxpool.Pool, contentID, title string, year int) {
	t.Helper()
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `
		INSERT INTO media_items (content_id, type, title, sort_title, year, genres)
		VALUES ($1, 'movie', $2, $2, $3, '{}'::text[])
	`, contentID, title, year); err != nil {
		t.Fatalf("seed media item %s: %v", contentID, err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = $1`, contentID)
	})
}

func orderedIDs(items []*models.MediaItem) []string {
	ids := make([]string, 0, len(items))
	for _, item := range items {
		ids = append(ids, item.ContentID)
	}
	return ids
}

// A mixed collection must still sort by when each member entered the
// selected library, even when a movie-only filter hides the TV members.
func TestCollectionMemberLibraryAddedAtDB(t *testing.T) {
	f := newLibraryReplaceItemsFixture(t)
	c, err := f.repo.GetByID(t.Context(), f.collectionID)
	if err != nil {
		t.Fatal(err)
	}
	first, second, series := f.id("a"), f.id("b"), f.id("c")
	season, episode, earlier := f.id("season"), f.id("episode"), f.id("earlier")
	batchEquivExec(t, f.pool, `UPDATE media_items SET type='series' WHERE content_id=$1`, series)
	batchEquivExec(t, f.pool, `UPDATE media_items SET created_at='2022-01-01' WHERE content_id=$1`, first)
	batchEquivExec(t, f.pool, `INSERT INTO media_item_libraries (content_id,media_folder_id,first_seen_at)
		VALUES ($1,$4,'2025-01-04 00:00:00+00'), ($2,$4,'2025-01-02 00:00:00+00'), ($3,$4,'2025-01-01 00:00:00+00')`, first, second, series, c.LibraryID)
	batchEquivExec(t, f.pool, `INSERT INTO seasons (content_id,series_id,season_number) VALUES ($1,$2,1)`, season, series)
	batchEquivExec(t, f.pool, `INSERT INTO episodes (content_id,series_id,season_id,season_number,episode_number,title)
		VALUES ($1,$3,$4,1,1,'One'), ($2,$3,$4,1,2,'Two')`, earlier, episode, series, season)
	batchEquivExec(t, f.pool, `INSERT INTO episode_libraries (episode_id,media_folder_id,first_seen_at)
		VALUES ($1,$3,'2025-01-01 00:00:00+00'), ($2,$3,'2025-01-03 00:00:00+00')`, earlier, episode, c.LibraryID)
	if err := f.repo.ReplaceItems(t.Context(), c.ID, []LibraryCollectionItemInput{
		{MediaItemID: second}, {MediaItemID: first},
		{MediaItemID: season, Kind: CollectionMemberSeason},
		{MediaItemID: episode, Kind: CollectionMemberEpisode},
	}); err != nil {
		t.Fatal(err)
	}
	resolver := NewCatalogResolver(NewBrowseRepository(f.pool), NewItemRepository(f.pool))
	req := CatalogRequest{Source: CatalogSourceLibraryCollection, CollectionID: c.ID, CursorPaging: true, Limit: 1}
	req.Query.LibraryIDs = []int{c.LibraryID}
	req.Query.Sort = QuerySort{Field: "added_at", Order: "desc"}
	req.Query.MediaScope = "movie"
	walkCollectionPages(t, resolver, req, AccessFilter{}, []string{first, second})
	req.Query.MediaScope = ""
	walkCollectionPages(t, resolver, req, AccessFilter{}, []string{first, episode, second, season})

	req.Limit = 4
	days := map[string]int{first: 4, episode: 3, second: 2, season: 1}
	for _, field := range []string{"added_at", "title", ""} {
		req.Query.Sort = QuerySort{Field: field}
		req.UseSourceOrder = field == ""
		page, err := resolver.Resolve(t.Context(), req, AccessFilter{})
		if err != nil {
			t.Fatal(err)
		}
		grouped := req
		grouped.GroupByWork = true
		grouped.Limit = 1
		walkCollectionPages(t, resolver, grouped, AccessFilter{}, contentIDsFromMediaItems(page.Items))
		grouped.Limit = req.Limit
		groupedPage, err := resolver.Resolve(t.Context(), grouped, AccessFilter{})
		if err != nil {
			t.Fatal(err)
		}
		preview, _, err := PreviewLibraryCollectionMembers(t.Context(), f.pool, c.ID, req.Query, "", AccessFilter{}, req.Limit, false)
		if err != nil {
			t.Fatal(err)
		}
		for source, items := range map[string][]*models.MediaItem{"catalog": page.Items, "grouped": groupedPage.Items, "preview": preview} {
			if len(items) != 4 {
				t.Fatalf("%s returned %d items, want 4", source, len(items))
			}
			for _, item := range items {
				want := time.Date(2025, time.January, days[item.ContentID], 0, 0, 0, 0, time.UTC)
				if item.AddedAt == nil || !item.AddedAt.Equal(want) {
					t.Errorf("sort %q: %s %s added at %v, want %v", field, source, item.ContentID, item.AddedAt, want)
				}
			}
		}
	}
}
