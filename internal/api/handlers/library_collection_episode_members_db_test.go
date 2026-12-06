package handlers

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// TestLibraryCollectionPageShowsEpisodeAndSeasonMembersDB pins that a synced
// collection's episode and season members are cards on its page, in member
// order, each naming its series and numbers, and that an episode of a series
// the viewer can't open is left out like a title would be.
func TestLibraryCollectionPageShowsEpisodeAndSeasonMembersDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	prefix := fmt.Sprintf("collection-episode-members-%d", time.Now().UnixNano())
	series, hiddenSeries := prefix+"-series", prefix+"-hidden"
	season, episode, hiddenEpisode := prefix+"-s1", prefix+"-s1e2", prefix+"-hidden-s1e1"
	var tv, hidden int
	for name, id := range map[string]*int{prefix: &tv, prefix + "-hidden": &hidden} {
		if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('series', $1, true) RETURNING id`, name).Scan(id); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		cleanup := context.Background()
		_, _ = pool.Exec(cleanup, `DELETE FROM library_collections WHERE slug = $1`, prefix)
		_, _ = pool.Exec(cleanup, `DELETE FROM media_items WHERE content_id = ANY($1)`, []string{series, hiddenSeries})
		_, _ = pool.Exec(cleanup, `DELETE FROM media_folders WHERE id = ANY($1)`, []int{tv, hidden})
	})
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO media_items (content_id, type, title, status, genres) VALUES ($1, 'series', 'The Series', 'matched', '{}'::text[]), ($2, 'series', 'Hidden Series', 'matched', '{}'::text[])`, []any{series, hiddenSeries}},
		{`INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2), ($3, $4)`, []any{series, tv, hiddenSeries, hidden}},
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
	c, err := repo.Create(ctx, catalog.CreateLibraryCollectionInput{LibraryID: tv, LibraryIDs: []int{tv, hidden},
		Slug: prefix, Title: "Holiday", CollectionType: "mdblist", Visibility: "visible"})
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.ReplaceItems(ctx, c.ID, []catalog.LibraryCollectionItemInput{
		{MediaItemID: hiddenEpisode, Kind: catalog.CollectionMemberEpisode},
		{MediaItemID: episode, Kind: catalog.CollectionMemberEpisode},
		{MediaItemID: season, Kind: catalog.CollectionMemberSeason},
	}); err != nil {
		t.Fatal(err)
	}

	h := NewLibraryCollectionHandler(repo, nil, catalog.NewItemRepository(pool), nil)
	h.FolderRepo = catalog.NewFolderRepository(pool)
	h.EpisodeRepo = catalog.NewEpisodeRepository(pool)
	h.SeasonRepo = catalog.NewSeasonRepository(pool)
	page, err := h.LibraryCollectionItemsPage(ctx, tv, c.ID, catalog.AccessFilter{AllowedLibraryIDs: []int{tv}}, userstore.CollectionItemsPageOptions{Limit: 10}, nil)
	if err != nil {
		t.Fatal(err)
	}
	type card struct {
		id, kind, series string
		season, episode  int
	}
	got := make([]card, 0, len(page.Items))
	for _, i := range page.Items {
		c := card{id: i.ContentID, kind: i.Type, series: i.SeriesID}
		if i.SeasonNumber != nil {
			c.season = *i.SeasonNumber
		}
		if i.EpisodeNumber != nil {
			c.episode = *i.EpisodeNumber
		}
		got = append(got, c)
	}
	want := []card{
		{id: episode, kind: "episode", series: series, season: 1, episode: 2},
		{id: season, kind: "season", series: series, season: 1},
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("cards = %+v, want %+v", got, want)
	}
}
