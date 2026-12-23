package sections

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

// TestLibraryCollectionRailShowsEpisodeAndSeasonMembersDB checks that a row
// showing a server collection lists its episode and season members with its
// titles, in curated order and under the collection's sort, and leaves out
// an episode of a series the viewer can't open.
func TestLibraryCollectionRailShowsEpisodeAndSeasonMembersDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	resetResolvedListCacheForTest()
	t.Cleanup(resetResolvedListCacheForTest)
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	prefix := fmt.Sprintf("member-rail-%d", time.Now().UnixNano())
	movie, series, hiddenSeries := prefix+"-movie", prefix+"-series", prefix+"-hidden"
	season, episode, hiddenEpisode := prefix+"-s1", prefix+"-s1e2", prefix+"-hidden-s1e1"
	var movies, tv, hidden int
	for name, id := range map[string]*int{prefix + "-movies": &movies, prefix + "-tv": &tv, prefix + "-hidden": &hidden} {
		if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('series', $1, true) RETURNING id`, name).Scan(id); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		cleanup := context.Background()
		_, _ = pool.Exec(cleanup, `DELETE FROM library_collections WHERE slug LIKE $1`, prefix+"%")
		_, _ = pool.Exec(cleanup, `DELETE FROM media_items WHERE content_id = ANY($1)`, []string{movie, series, hiddenSeries})
		_, _ = pool.Exec(cleanup, `DELETE FROM media_folders WHERE id = ANY($1)`, []int{movies, tv, hidden})
	})
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO media_items (content_id, type, title, status, genres) VALUES ($1, 'movie', 'Alpha Movie', 'matched', '{}'::text[]), ($2, 'series', 'Show', 'matched', '{}'::text[]), ($3, 'series', 'Hidden', 'matched', '{}'::text[])`, []any{movie, series, hiddenSeries}},
		{`INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2), ($3, $4), ($5, $6)`, []any{movie, movies, series, tv, hiddenSeries, hidden}},
		{`INSERT INTO seasons (content_id, series_id, season_number, title) VALUES ($1, $2, 1, 'Season 1')`, []any{season, series}},
		{`INSERT INTO episodes (content_id, series_id, season_id, season_number, episode_number, title) VALUES ($1, $2, $3, 1, 2, 'Two')`, []any{episode, series, season}},
		{`INSERT INTO episodes (content_id, series_id, season_number, episode_number, title) VALUES ($1, $2, 1, 1, 'Hidden One')`, []any{hiddenEpisode, hiddenSeries}},
		{`INSERT INTO episode_libraries (episode_id, media_folder_id) VALUES ($1, $2), ($3, $4)`, []any{episode, tv, hiddenEpisode, hidden}},
	} {
		if _, err := pool.Exec(ctx, q.sql, q.args...); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}

	repo := catalog.NewLibraryCollectionRepository(pool)
	fetcher := NewFetcher(pool)
	fetcher.CollectionRepo = repo
	viewer := catalog.AccessFilter{AllowedLibraryIDs: []int{movies, tv}}
	for _, tc := range []struct {
		name string
		sort json.RawMessage
		want []string
	}{
		{"curated", nil, []string{episode, movie, season}},
		{"by title", json.RawMessage(`{"field":"title","order":"asc"}`), []string{movie, season, episode}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, err := repo.Create(ctx, catalog.CreateLibraryCollectionInput{LibraryID: tv, LibraryIDs: []int{movies, tv, hidden},
				Slug: prefix + "-" + tc.name, Title: "Holiday " + tc.name, CollectionType: "mdblist", Visibility: "visible", SortConfig: tc.sort})
			if err != nil {
				t.Fatal(err)
			}
			if err := repo.ReplaceItems(ctx, c.ID, []catalog.LibraryCollectionItemInput{
				{MediaItemID: episode, Kind: catalog.CollectionMemberEpisode},
				{MediaItemID: hiddenEpisode, Kind: catalog.CollectionMemberEpisode},
				{MediaItemID: movie},
				{MediaItemID: season, Kind: catalog.CollectionMemberSeason},
			}); err != nil {
				t.Fatal(err)
			}
			got, err := fetcher.FetchOne(ctx, ResolvedSection{
				ID: prefix + "-" + tc.name, SectionType: SectionCollection, Title: "Row", ItemLimit: 5,
				Config: json.RawMessage(fmt.Sprintf(`{"library_collection_id":%q}`, c.ID)),
			}, nil, nil, 0, "", viewer)
			if err != nil {
				t.Fatal(err)
			}
			assertContentIDs(t, "rail", railContentIDs(got.Items), tc.want...)
		})
	}
}
