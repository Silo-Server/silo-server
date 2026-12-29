package handlers

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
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

// Plays and resume points are recorded against episodes, so a season member
// takes those of its own episodes, as its series does of all of them: in the
// plays and progress sorts, in the in_progress rule and on the cards.
func TestLibraryCollectionCreditsEpisodePlaysToSeasonMembersDB(t *testing.T) {
	f := seedEpisodeMembersFixture(t)
	ctx := t.Context()
	untouched, started, watched := f.series+"-untouched", f.series+"-started", f.series+"-watched"
	profile := f.series + "-profile"
	var userID int
	if err := f.pool.QueryRow(ctx, `INSERT INTO users (username, role) VALUES ($1, 'user') RETURNING id`, profile).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = f.pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, userID) })
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO user_profiles (id, user_id, name) VALUES ($1, $2, 'p')`, []any{profile, userID}},
		{`INSERT INTO seasons (content_id, series_id, season_number, title) VALUES ($1, $4, 2, 'Two'), ($2, $4, 3, 'Three'), ($3, $4, 4, 'Four')`, []any{untouched, started, watched, f.series}},
		{`INSERT INTO episodes (content_id, series_id, season_id, season_number, episode_number, title)
		  SELECT s.content_id || '-e' || n, s.series_id, s.content_id, s.season_number, n, 'Episode'
		  FROM seasons s, generate_series(1, 3) n WHERE s.content_id = ANY($1) AND (n < 3 OR s.content_id = $2)`, []any{[]string{untouched, started, watched}, watched}},
		// An episode without a season row must not empty the negated rule.
		{`INSERT INTO episodes (content_id, series_id, season_number, episode_number, title) VALUES ($1::text || '-loose', $1, 5, 1, 'Loose')`, []any{f.series}},
		{`INSERT INTO episode_libraries (episode_id, media_folder_id) SELECT content_id, $2 FROM episodes WHERE series_id = $1 ON CONFLICT DO NOTHING`, []any{f.series, f.tv}},
		{`INSERT INTO user_watch_history (id, user_id, profile_id, media_item_id, completed, watched_at)
		  SELECT $1::text || '-play' || n, $2, $3, $1::text || '-e1', true, NOW() - INTERVAL '1 day' * n FROM generate_series(1, 2) n`, []any{started, userID, profile}},
		{`INSERT INTO user_watch_progress (user_id, profile_id, media_item_id, position_seconds, duration_seconds, completed, updated_at)
		  VALUES ($1, $2, $3::text || '-e2', 300, 1500, false, NOW()), ($1, $2, $4::text || '-e1', 0, 1500, true, NOW()), ($1, $2, $5::text || '-loose', 300, 1500, false, NOW())`, []any{userID, profile, started, watched, f.series}},
	} {
		if _, err := f.pool.Exec(ctx, q.sql, q.args...); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	if err := f.repo.ReplaceItems(ctx, f.collectionID, []catalog.LibraryCollectionItemInput{
		{MediaItemID: untouched, Kind: catalog.CollectionMemberSeason},
		{MediaItemID: watched, Kind: catalog.CollectionMemberSeason},
		{MediaItemID: f.series},
		{MediaItemID: started, Kind: catalog.CollectionMemberSeason},
	}); err != nil {
		t.Fatal(err)
	}

	provider := pgstore.NewPostgresProvider(f.pool)
	resolver := catalog.NewCatalogResolver(catalog.NewBrowseRepository(f.pool), catalog.NewItemRepository(f.pool)).WithUserStoreProvider(provider)
	viewer := catalog.AccessFilter{UserID: userID, ProfileID: profile, AllowedLibraryIDs: []int{f.tv}}
	resolve := func(edit func(*catalog.CatalogRequest)) ([]*models.MediaItem, []string) {
		t.Helper()
		req := catalog.CatalogRequest{Source: catalog.CatalogSourceLibraryCollection, CollectionID: f.collectionID, CursorPaging: true, Limit: 10}
		edit(&req)
		page, err := resolver.Resolve(ctx, req, viewer)
		if err != nil {
			t.Fatal(err)
		}
		ids := make([]string, 0, len(page.Items))
		for _, item := range page.Items {
			ids = append(ids, item.ContentID)
		}
		return page.Items, ids
	}
	store, err := provider.ForUser(ctx, userID)
	if err != nil {
		t.Fatal(err)
	}
	// The series also has the fixture's own episode and the loose one.
	plays := map[string]int{f.series: 3, started: 2, watched: 1}
	progress := map[string]float64{f.series: 2.0 / 9, started: 1.0 / 2, watched: 1.0 / 3}
	for field, want := range map[string][]string{
		"plays":    {f.series, started, watched, untouched},
		"progress": {started, watched, f.series, untouched},
	} {
		items, got := resolve(func(req *catalog.CatalogRequest) {
			req.Query.Sort = catalog.QuerySort{Field: field, Order: "desc"}
		})
		if !slices.Equal(got, want) {
			t.Errorf("%s order = %v, want %v", field, got, want)
		}
		metrics := (&ItemsHandler{}).listSortMetrics(ctx, items, field, catalog.AccessFilter{}, nil, store, userID, profile)
		if metrics[untouched] != nil {
			t.Errorf("%s metrics of the untouched season = %+v, want none", field, metrics[untouched])
		}
		for id := range plays {
			got := metrics[id]
			if field == "plays" && (got == nil || got.PlayCount == nil || *got.PlayCount != plays[id]) {
				t.Errorf("plays of %s = %+v, want %d", id, got, plays[id])
			}
			if field == "progress" && (got == nil || got.ProgressRatio == nil || *got.ProgressRatio != progress[id]) {
				t.Errorf("progress of %s = %+v, want %v", id, got, progress[id])
			}
		}
	}
	for value, want := range map[bool][]string{true: {f.series, started}, false: {untouched, watched}} {
		_, got := resolve(func(req *catalog.CatalogRequest) {
			req.UseSourceOrder = true
			req.Query.Match = "all"
			req.Query.Groups = []catalog.QueryGroup{{Match: "all", Rules: []catalog.QueryRule{{Field: "in_progress", Op: "is", Value: value}}}}
		})
		if !slices.Equal(got, want) {
			t.Errorf("in progress %v = %v, want %v", value, got, want)
		}
	}
}

// A synced list converted to manual keeps the episodes and seasons a
// replacement lists, and one that was removed can be put back while the
// collection's libraries still hold it.
func TestManualCollectionEditsKeepEpisodeAndSeasonMembersDB(t *testing.T) {
	f := seedEpisodeMembersFixture(t)
	ctx := t.Context()
	missing := f.series + "-s9"
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`UPDATE library_collections SET collection_type = 'manual' WHERE id = $1`, []any{f.collectionID}},
		{`INSERT INTO seasons (content_id, series_id, season_number) VALUES ($1, $2, 9)`, []any{missing, f.series}},
	} {
		if _, err := f.pool.Exec(ctx, q.sql, q.args...); err != nil {
			t.Fatal(err)
		}
	}
	h := &LibraryCollectionHandler{repo: f.repo, itemRepo: catalog.NewItemRepository(f.pool)}
	members := func() []string {
		t.Helper()
		items, err := f.repo.ListItems(ctx, f.collectionID)
		if err != nil {
			t.Fatal(err)
		}
		got := make([]string, 0, len(items))
		for _, item := range items {
			got = append(got, item.Kind+":"+item.MediaItemID)
		}
		return got
	}
	refs := []AdminCollectionItemRef{{ContentID: f.season}, {ContentID: missing}, {ContentID: f.episode}}
	res, err := h.ReplaceAdminCollectionItems(WithAdminCollectionExpectedRevision(ctx, -1), f.collectionID, refs)
	if err != nil || res.Matched != 2 || res.Unmatched != 1 || res.Removed != 1 {
		t.Fatalf("replace = %+v err=%v, want 2 kept, 1 removed and the new season unmatched", res, err)
	}
	want := []string{"season:" + f.season, "episode:" + f.episode}
	if got := members(); !slices.Equal(got, want) {
		t.Fatalf("members = %v, want %v", got, want)
	}
	for position, id := range []string{f.season, f.episode} {
		if err := h.RemoveAdminCollectionItem(ctx, f.collectionID, id); err != nil {
			t.Fatal(err)
		}
		if err := h.AddAdminCollectionItem(ctx, f.collectionID, id, position); err != nil {
			t.Errorf("putting back %s: %v", id, err)
		}
	}
	if got := members(); !slices.Equal(got, want) {
		t.Errorf("members after undo = %v, want %v", got, want)
	}
	if err := h.AddAdminCollectionItem(ctx, f.collectionID, missing, 0); !errors.Is(err, catalog.ErrLibraryCollectionItemNotFound) {
		t.Errorf("adding a season without a file: err = %v, want not found", err)
	}

	// The editor's list names each member with its series, as nothing else
	// there tells two shows' seasons or episodes apart.
	page, err := h.AdminCollectionItemsPage(ctx, f.collectionID, userstore.CollectionItemsPageOptions{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]string{f.season: "The Series - Season 1", f.episode: "The Series - S01E02 - Two"}; !maps.Equal(page.Titles, want) {
		t.Errorf("editor titles = %v, want %v", page.Titles, want)
	}
	// An untitled episode shows its code alone, as its card does.
	if _, err := f.pool.Exec(ctx, `UPDATE episodes SET title = 'Episode 2' WHERE content_id = $1`, f.episode); err != nil {
		t.Fatal(err)
	}
	page, err = h.AdminCollectionItemsPage(ctx, f.collectionID, userstore.CollectionItemsPageOptions{Limit: 10})
	if err != nil || page.Titles[f.episode] != "The Series - S01E02" {
		t.Errorf("untitled episode = %q (%v), want The Series - S01E02", page.Titles[f.episode], err)
	}
}
