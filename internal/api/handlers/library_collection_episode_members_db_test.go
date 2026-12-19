package handlers

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// episodeMembersFixture is a synced collection in library tv holding, in
// order, an episode of a series in a second library, an episode of the
// series in tv, and a season of that series.
type episodeMembersFixture struct {
	pool                    *pgxpool.Pool
	repo                    *catalog.LibraryCollectionRepository
	collectionID            string
	series, season, episode string
	tv                      int
}

func seedEpisodeMembersFixture(t *testing.T) episodeMembersFixture {
	t.Helper()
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
	f := episodeMembersFixture{pool: pool, series: prefix + "-series", season: prefix + "-s1", episode: prefix + "-s1e2"}
	hiddenSeries, hiddenEpisode := prefix+"-hidden", prefix+"-hidden-s1e1"
	var hidden int
	for name, id := range map[string]*int{prefix: &f.tv, prefix + "-hidden": &hidden} {
		if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('series', $1, true) RETURNING id`, name).Scan(id); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		cleanup := context.Background()
		_, _ = pool.Exec(cleanup, `DELETE FROM library_collections WHERE slug = $1`, prefix)
		_, _ = pool.Exec(cleanup, `DELETE FROM media_items WHERE content_id = ANY($1)`, []string{f.series, hiddenSeries})
		_, _ = pool.Exec(cleanup, `DELETE FROM media_folders WHERE id = ANY($1)`, []int{f.tv, hidden})
	})
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO media_items (content_id, type, title, status, genres) VALUES ($1, 'series', 'The Series', 'matched', '{}'::text[]), ($2, 'series', 'Hidden Series', 'matched', '{}'::text[])`, []any{f.series, hiddenSeries}},
		{`INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2), ($3, $4)`, []any{f.series, f.tv, hiddenSeries, hidden}},
		{`INSERT INTO seasons (content_id, series_id, season_number, title) VALUES ($1, $2, 1, 'Season 1')`, []any{f.season, f.series}},
		{`INSERT INTO episodes (content_id, series_id, season_id, season_number, episode_number, title) VALUES ($1, $2, $3, 1, 2, 'Two')`, []any{f.episode, f.series, f.season}},
		{`INSERT INTO episodes (content_id, series_id, season_number, episode_number, title) VALUES ($1, $2, 1, 1, 'Hidden One')`, []any{hiddenEpisode, hiddenSeries}},
		{`INSERT INTO episode_libraries (episode_id, media_folder_id) VALUES ($1, $2), ($3, $4)`, []any{f.episode, f.tv, hiddenEpisode, hidden}},
	} {
		if _, err := pool.Exec(ctx, q.sql, q.args...); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}

	f.repo = catalog.NewLibraryCollectionRepository(pool)
	c, err := f.repo.Create(ctx, catalog.CreateLibraryCollectionInput{LibraryID: f.tv, LibraryIDs: []int{f.tv, hidden},
		Slug: prefix, Title: "Holiday", CollectionType: "mdblist", Visibility: "visible"})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.repo.ReplaceItems(ctx, c.ID, []catalog.LibraryCollectionItemInput{
		{MediaItemID: hiddenEpisode, Kind: catalog.CollectionMemberEpisode},
		{MediaItemID: f.episode, Kind: catalog.CollectionMemberEpisode},
		{MediaItemID: f.season, Kind: catalog.CollectionMemberSeason},
	}); err != nil {
		t.Fatal(err)
	}
	f.collectionID = c.ID
	return f
}

// TestLibraryCollectionPageShowsEpisodeAndSeasonMembersDB pins that a synced
// collection's episode and season members are cards on its page, in member
// order, each naming its series and numbers, on the collection's page and in
// the catalog alike, and that an episode of a series the viewer can't open is
// left out like a title would be.
func TestLibraryCollectionPageShowsEpisodeAndSeasonMembersDB(t *testing.T) {
	f := seedEpisodeMembersFixture(t)
	ctx := t.Context()
	viewer := catalog.AccessFilter{AllowedLibraryIDs: []int{f.tv}}

	h := NewLibraryCollectionHandler(f.repo, nil, catalog.NewItemRepository(f.pool), nil)
	h.FolderRepo = catalog.NewFolderRepository(f.pool)
	h.EpisodeRepo = catalog.NewEpisodeRepository(f.pool)
	h.SeasonRepo = catalog.NewSeasonRepository(f.pool)
	page, err := h.LibraryCollectionItemsPage(ctx, f.tv, f.collectionID, viewer, userstore.CollectionItemsPageOptions{Limit: 10}, nil)
	if err != nil {
		t.Fatal(err)
	}
	type card struct {
		id, kind, series string
		season, episode  int
	}
	cards := func(items []itemListResponse) []card {
		got := make([]card, 0, len(items))
		for _, i := range items {
			c := card{id: i.ContentID, kind: i.Type, series: i.SeriesID}
			if i.SeasonNumber != nil {
				c.season = *i.SeasonNumber
			}
			if i.EpisodeNumber != nil {
				c.episode = *i.EpisodeNumber
			}
			got = append(got, c)
		}
		return got
	}
	want := []card{
		{id: f.episode, kind: "episode", series: f.series, season: 1, episode: 2},
		{id: f.season, kind: "season", series: f.series, season: 1},
	}
	if got := cards(page.Items); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("cards = %+v, want %+v", got, want)
	}

	// The catalog, which the web collection page reads, gives the same cards.
	items := catalog.NewItemRepository(f.pool)
	browse := NewCatalogHandler(catalog.NewCatalogResolver(catalog.NewBrowseRepository(f.pool), items), &ItemsHandler{
		itemRepo: items, episodeRepo: catalog.NewEpisodeRepository(f.pool), seasonRepo: catalog.NewSeasonRepository(f.pool),
	})
	view, err := browse.Browse(ctx, ItemViewer{Access: viewer}, catalog.CatalogRequest{
		Source: catalog.CatalogSourceLibraryCollection, CollectionID: f.collectionID, CursorPaging: true, UseSourceOrder: true, Limit: 10,
	}, false)
	if err != nil {
		t.Fatal(err)
	}
	if got := cards(view.Items); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("catalog cards = %+v, want %+v", got, want)
	}
}

// TestSectionSeasonCardNamesItsSeriesDB pins that a home row's season card,
// which a row showing a collection can hold, names its series and number.
func TestSectionSeasonCardNamesItsSeriesDB(t *testing.T) {
	f := seedEpisodeMembersFixture(t)
	rows := &SectionHandler{SeasonRepo: catalog.NewSeasonRepository(f.pool)}
	meta := rows.listSectionSeasonItemMeta(t.Context(), []*models.MediaItem{{ContentID: f.season, Type: "season"}, {ContentID: f.series, Type: "series"}})
	got, ok := meta[f.season]
	if len(meta) != 1 || !ok || got.SeriesID == nil || *got.SeriesID != f.series || got.SeriesTitle != "The Series" || got.SeasonNumber == nil || *got.SeasonNumber != 1 {
		t.Fatalf("season row meta = %+v", meta)
	}
}
