package jellycompat

import (
	"context"
	"fmt"
	"net/url"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/config"
)

// TestBoxSetChildrenListsEpisodeAndSeasonMembersDB: a stored collection's
// episode and season members are BoxSet children in curated order, sorted or
// not, as an Episode with its series and numbers and as a Season a client can
// open, and an episode of a series the viewer can't see (another library, or
// a rating above the viewer's) is neither listed nor counted. Play all plays
// an episode member as it is and a season member as its episodes, each once,
// and pages only what the viewer can play.
func TestBoxSetChildrenListsEpisodeAndSeasonMembersDB(t *testing.T) {
	pool, suffix := jellyfin12CompatPool(t)
	ctx := context.Background()
	prefix := fmt.Sprintf("jf-boxset-members-%d", suffix)
	series, hiddenSeries := prefix+"-series", prefix+"-hidden"
	season, episode, hiddenEpisode := prefix+"-s1", prefix+"-s1e2", prefix+"-hidden-s1e1"
	matureSeries, matureEpisode := prefix+"-mature", prefix+"-mature-s1e1"

	var tv, hidden int
	for name, id := range map[string]*int{prefix: &tv, prefix + "-hidden": &hidden} {
		if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('series', $1, TRUE) RETURNING id`, name).Scan(id); err != nil {
			t.Fatalf("seed folder: %v", err)
		}
	}
	collections := catalog.NewLibraryCollectionRepository(pool)
	collection, err := collections.Create(ctx, catalog.CreateLibraryCollectionInput{
		LibraryID: tv, LibraryIDs: []int{tv, hidden}, Slug: prefix, Title: "Holiday",
		CollectionType: "mdblist", Visibility: "visible",
	})
	if err != nil {
		t.Fatalf("create collection: %v", err)
	}
	t.Cleanup(func() {
		cleanup := context.Background()
		_, _ = pool.Exec(cleanup, `DELETE FROM library_collections WHERE id = $1`, collection.ID)
		_, _ = pool.Exec(cleanup, `DELETE FROM media_items WHERE content_id = ANY($1)`, []string{series, hiddenSeries, matureSeries})
		_, _ = pool.Exec(cleanup, `DELETE FROM media_folders WHERE id = ANY($1)`, []int{tv, hidden})
	})
	jellyfin12Exec(t, pool, `INSERT INTO media_items (content_id, type, title, status, genres) VALUES ($1, 'series', 'The Series', 'matched', '{}'::text[]), ($2, 'series', 'Hidden Series', 'matched', '{}'::text[])`, series, hiddenSeries)
	jellyfin12Exec(t, pool, `INSERT INTO media_items (content_id, type, title, status, genres, content_rating, content_rating_age) VALUES ($1, 'series', 'Mature Series', 'matched', '{}'::text[], 'TV-MA', 17)`, matureSeries)
	jellyfin12Exec(t, pool, `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2), ($3, $4), ($5, $2)`, series, tv, hiddenSeries, hidden, matureSeries)
	jellyfin12Exec(t, pool, `INSERT INTO episodes (content_id, series_id, season_number, episode_number, title, overview, runtime, still_path, imdb_id, tmdb_id, tvdb_id) VALUES ($1, $2, 1, 1, 'Mature One', '', 0, '', '', '', '')`, matureEpisode, matureSeries)
	jellyfin12Exec(t, pool, `INSERT INTO episode_libraries (episode_id, media_folder_id) VALUES ($1, $2)`, matureEpisode, tv)
	jellyfin12Exec(t, pool, `INSERT INTO seasons (content_id, series_id, season_number, title, poster_path) VALUES ($1, $2, 1, 'Season 1', 'season-1.jpg')`, season, series)
	jellyfin12Exec(t, pool, `INSERT INTO episodes (content_id, series_id, season_id, season_number, episode_number, title, overview, runtime, still_path, imdb_id, tmdb_id, tvdb_id) VALUES ($1, $2, $3, 1, 2, 'Two', '', 0, '', '', '', '')`, episode, series, season)
	jellyfin12Exec(t, pool, `INSERT INTO episodes (content_id, series_id, season_number, episode_number, title, overview, runtime, still_path, imdb_id, tmdb_id, tvdb_id) VALUES ($1, $2, 1, 1, 'Hidden One', '', 0, '', '', '', '')`, hiddenEpisode, hiddenSeries)
	jellyfin12Exec(t, pool, `INSERT INTO episodes (content_id, series_id, season_id, season_number, episode_number, title, overview, runtime, still_path, imdb_id, tmdb_id, tvdb_id) VALUES ($1, $2, $3, 1, 3, 'Three', '', 0, '', '', '', '')`, prefix+"-s1e3", series, season)
	jellyfin12Exec(t, pool, `INSERT INTO episodes (content_id, series_id, season_number, episode_number, title, overview, runtime, still_path, imdb_id, tmdb_id, tvdb_id) VALUES ($1, $2, 2, 1, 'Elsewhere', '', 0, '', '', '', '')`, prefix+"-s2e1", series)
	jellyfin12Exec(t, pool, `INSERT INTO episode_libraries (episode_id, media_folder_id) VALUES ($1, $2), ($3, $4), ($5, $2), ($6, $4)`, episode, tv, hiddenEpisode, hidden, prefix+"-s1e3", prefix+"-s2e1")
	seedEpisodeFiles(t, pool, series, hiddenSeries, matureSeries)
	if err := collections.ReplaceItems(ctx, collection.ID, []catalog.LibraryCollectionItemInput{
		{MediaItemID: matureEpisode, Kind: catalog.CollectionMemberEpisode},
		{MediaItemID: hiddenEpisode, Kind: catalog.CollectionMemberEpisode},
		{MediaItemID: episode, Kind: catalog.CollectionMemberEpisode},
		{MediaItemID: prefix + "-s2e1", Kind: catalog.CollectionMemberEpisode},
		{MediaItemID: season, Kind: catalog.CollectionMemberSeason},
	}); err != nil {
		t.Fatalf("fill collection: %v", err)
	}

	viewer := func(context.Context, int, string) catalog.AccessFilter {
		return catalog.AccessFilter{AllowedLibraryIDs: []int{tv}, MaturityLimits: access.MaturityLimits{MaxContentRating: "PG", AllowUnratedContent: true}}
	}
	browse := catalog.NewBrowseRepository(pool)
	codec := NewResourceIDCodec()
	h := &ItemsHandler{
		content: &visibleLibrariesContent{
			directContentService: &directContentService{browseRepo: browse, accessFilter: viewer},
			libraries:            []upstreamUserLibrary{{ID: tv, Name: "TV", Type: "series"}},
		},
		userData:     &mockUserDataService{},
		codec:        codec,
		mapper:       newMapper(codec, &config.Config{}),
		collections:  collections,
		browseRepo:   browse,
		episodeRepo:  catalog.NewEpisodeRepository(pool),
		accessFilter: viewer,
	}
	parentID := codec.EncodeStringID(EncodedIDCollection, collection.ID)
	seriesID := codec.EncodeStringID(EncodedIDItem, series)
	want := []boxSetChild{
		{id: codec.EncodeStringID(EncodedIDItem, episode), kind: "Episode", name: "Two", seriesID: seriesID, index: 2, parentIndex: 1},
		{id: codec.EncodeStringID(EncodedIDSeason, season), kind: "Season", name: "Season 1", seriesID: seriesID, index: 1, primary: true},
	}
	for _, query := range []string{"", "&SortBy=SortName"} {
		result := performItemsRequest(t, h, "/Items?ParentId="+url.QueryEscape(parentID)+query)
		if got := boxSetChildren(result.Items); fmt.Sprint(got) != fmt.Sprint(want) || result.TotalRecordCount != 2 {
			t.Fatalf("children%s = %+v (total %d), want %+v (total 2)", query, got, result.TotalRecordCount, want)
		}
	}
	// Jellyfin apps load a collection as one row per type, and Android TV loads
	// everything but its movies and series as one.
	for query, wantRow := range map[string][]boxSetChild{
		"&IncludeItemTypes=Episode":                  want[:1],
		"&IncludeItemTypes=Season&SortBy=SortName":   want[1:],
		"&IncludeItemTypes=Season&Recursive=true":    want[1:],
		"&ExcludeItemTypes=Movie,Series":             want,
		"&ExcludeItemTypes=Season":                   want[:1],
		"&IncludeItemTypes=Series":                   {},
		"&IncludeItemTypes=Episode&MediaTypes=Audio": {},
	} {
		result := performItemsRequest(t, h, "/Items?ParentId="+url.QueryEscape(parentID)+query)
		if got := boxSetChildren(result.Items); fmt.Sprint(got) != fmt.Sprint(wantRow) || result.TotalRecordCount != len(wantRow) {
			t.Errorf("children%s = %+v (total %d), want %+v", query, got, result.TotalRecordCount, wantRow)
		}
	}
	// A season without its own poster advertises none: the image endpoint
	// serves a season's own poster, never its series'.
	jellyfin12Exec(t, pool, `UPDATE seasons SET poster_path = '' WHERE content_id = $1`, season)
	jellyfin12Exec(t, pool, `UPDATE media_items SET poster_path = 'series.jpg' WHERE content_id = $1`, series)
	want[1].primary = false
	if got := boxSetChildren(performItemsRequest(t, h, "/Items?ParentId="+url.QueryEscape(parentID)).Items); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("children of a posterless season = %+v, want %+v", got, want)
	}

	leaves := performItemsRequest(t, h, "/Items?ParentId="+url.QueryEscape(parentID)+"&Recursive=true&Filters=IsNotFolder")
	names := make([]string, 0, len(leaves.Items))
	for _, item := range leaves.Items {
		names = append(names, item.Type+" "+item.Name)
	}
	if want := []string{"Episode Two", "Episode Three"}; !slices.Equal(names, want) || leaves.TotalRecordCount != 2 {
		t.Errorf("play all = %v (total %d), want %v (total 2)", names, leaves.TotalRecordCount, want)
	}
	first := performItemsRequest(t, h, "/Items?ParentId="+url.QueryEscape(parentID)+"&Recursive=true&Filters=IsNotFolder&Limit=1")
	if len(first.Items) != 1 || first.Items[0].Name != "Two" || first.TotalRecordCount != 2 {
		t.Errorf("play all first page = %d items (total %d), want Two (total 2)", len(first.Items), first.TotalRecordCount)
	}
	checkSeasonMemberWatchState(t, h, parentID, episode, prefix+"-s1e3")
	checkSeasonPlaysInOrder(t, pool, h, series, season, tv, hidden)

	// Playback can mark a file missing before a scan removes the episode's
	// library row. Play all then leaves the episode out, as a member and as
	// part of its season.
	jellyfin12Exec(t, pool, `UPDATE media_files SET missing_since = NOW() WHERE episode_id = $1`, episode)
	left := performItemsRequest(t, h, "/Items?ParentId="+url.QueryEscape(parentID)+"&Recursive=true&Filters=IsNotFolder")
	for _, item := range left.Items {
		if item.Name == "Two" {
			t.Error("play all includes an episode whose only file is missing")
		}
	}
	if len(left.Items) == 0 || left.TotalRecordCount != len(left.Items) {
		t.Errorf("play all beside a missing file = %d items (total %d), want the season's other episodes", len(left.Items), left.TotalRecordCount)
	}
}

// checkSeasonMemberWatchState: a season member is played once the viewer
// finished every episode of it they can play, and counts the ones left until
// then.
func checkSeasonMemberWatchState(t *testing.T, h *ItemsHandler, parentID, episode, other string) {
	t.Helper()
	watched := &progressUserData{progress: map[string]*upstreamProgress{episode: {MediaItemID: episode, Completed: true}}}
	h.userData = watched
	seasonUserData := func() *itemUserDataDTO {
		t.Helper()
		for _, item := range performItemsRequest(t, h, "/Items?ParentId="+url.QueryEscape(parentID)).Items {
			if item.Type == "Season" {
				return item.UserData
			}
		}
		t.Fatal("no season child")
		return nil
	}
	if got := seasonUserData(); got == nil || got.Played || got.UnplayedItemCount != 1 {
		t.Fatalf("season with one of two episodes finished = %+v, want unplayed with one left", got)
	}
	watched.progress[other] = &upstreamProgress{MediaItemID: other, Completed: true}
	if got := seasonUserData(); got == nil || !got.Played || got.UnplayedItemCount != 0 {
		t.Fatalf("season with both episodes finished = %+v, want played", got)
	}
}

// progressUserData answers the progress it holds for the items asked about.
type progressUserData struct {
	mockUserDataService
	progress map[string]*upstreamProgress
}

func (p *progressUserData) ListProgressByMediaItems(_ context.Context, _ *Session, ids []string) (map[string]*upstreamProgress, error) {
	out := make(map[string]*upstreamProgress)
	for _, id := range ids {
		if progress, ok := p.progress[id]; ok {
			out[id] = progress
		}
	}
	return out, nil
}

// boxSetChild is what a BoxSet child shows of itself.
type boxSetChild struct {
	id, kind, name, seriesID string
	index, parentIndex       int
	primary                  bool
}

func boxSetChildren(items []baseItemDTO) []boxSetChild {
	got := make([]boxSetChild, 0, len(items))
	for _, item := range items {
		c := boxSetChild{id: item.ID, kind: item.Type, name: item.Name, seriesID: item.SeriesID, primary: item.ImageTags["Primary"] != ""}
		if item.IndexNumber != nil {
			c.index = *item.IndexNumber
		}
		if item.ParentIndexNumber != nil {
			c.parentIndex = *item.ParentIndexNumber
		}
		got = append(got, c)
	}
	return got
}

// TestCompatSeasonListItemsNeedAnEpisodeTheViewerCanOpenDB: a season member
// of a series that spans libraries is listed only when one of its episodes
// sits in a library the viewer may open, and counts only those episodes.
func TestCompatSeasonListItemsNeedAnEpisodeTheViewerCanOpenDB(t *testing.T) {
	pool, suffix := jellyfin12CompatPool(t)
	ctx := context.Background()
	prefix := fmt.Sprintf("jf-season-access-%d", suffix)
	series, open, closed := prefix+"-series", prefix+"-s1", prefix+"-s2"

	var tv, hidden int
	for name, id := range map[string]*int{prefix: &tv, prefix + "-hidden": &hidden} {
		if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('series', $1, TRUE) RETURNING id`, name).Scan(id); err != nil {
			t.Fatalf("seed folder: %v", err)
		}
	}
	t.Cleanup(func() {
		cleanup := context.Background()
		_, _ = pool.Exec(cleanup, `DELETE FROM media_items WHERE content_id = $1`, series)
		_, _ = pool.Exec(cleanup, `DELETE FROM media_folders WHERE id = ANY($1)`, []int{tv, hidden})
	})
	jellyfin12Exec(t, pool, `INSERT INTO media_items (content_id, type, title, status, genres) VALUES ($1, 'series', 'The Series', 'matched', '{}'::text[])`, series)
	jellyfin12Exec(t, pool, `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2), ($1, $3)`, series, tv, hidden)
	jellyfin12Exec(t, pool, `INSERT INTO seasons (content_id, series_id, season_number, title) VALUES ($1, $3, 1, 'Season 1'), ($2, $3, 2, 'Season 2')`, open, closed, series)
	jellyfin12Exec(t, pool, `INSERT INTO episodes (content_id, series_id, season_id, season_number, episode_number, title, overview, runtime, still_path, imdb_id, tmdb_id, tvdb_id) VALUES
		($1, $4, $5, 1, 1, 'One', '', 0, '', '', '', ''), ($2, $4, $5, 1, 2, 'Two', '', 0, '', '', '', ''), ($3, $4, $6, 2, 1, 'Closed', '', 0, '', '', '', '')`,
		prefix+"-s1e1", prefix+"-s1e2", prefix+"-s2e1", series, open, closed)
	jellyfin12Exec(t, pool, `INSERT INTO episode_libraries (episode_id, media_folder_id) VALUES ($1, $4), ($2, $5), ($3, $5)`,
		prefix+"-s1e1", prefix+"-s1e2", prefix+"-s2e1", tv, hidden)

	viewer := func(context.Context, int, string) catalog.AccessFilter {
		return catalog.AccessFilter{AllowedLibraryIDs: []int{tv}}
	}
	h := &ItemsHandler{browseRepo: catalog.NewBrowseRepository(pool), accessFilter: viewer}
	seasons, err := h.fetchCompatSeasonListItems(ctx, &Session{}, []string{open, closed})
	if err != nil {
		t.Fatalf("fetchCompatSeasonListItems: %v", err)
	}
	item, ok := seasons[open]
	if len(seasons) != 1 || !ok || item.EpisodeCount == nil || *item.EpisodeCount != 1 {
		t.Fatalf("seasons = %+v, want only %s with one episode", seasons, open)
	}

	// An episode that is also in a disabled library is hidden everywhere, as
	// Play all hides it, so the season doesn't count it.
	var off int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('series', $1, TRUE) RETURNING id`, prefix+"-off").Scan(&off); err != nil {
		t.Fatalf("seed folder: %v", err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = $1`, off) })
	jellyfin12Exec(t, pool, `INSERT INTO episode_libraries (episode_id, media_folder_id) VALUES ($1, $2), ($1, $3)`, prefix+"-s1e2", tv, off)
	disabled := func(context.Context, int, string) catalog.AccessFilter {
		return catalog.AccessFilter{DisabledLibraryIDs: []int{off}}
	}
	h.accessFilter = disabled
	seasons, err = h.fetchCompatSeasonListItems(ctx, &Session{}, []string{open})
	if err != nil {
		t.Fatalf("fetchCompatSeasonListItems: %v", err)
	}
	if item := seasons[open]; item.EpisodeCount == nil || *item.EpisodeCount != 1 {
		t.Fatalf("season beside a disabled library = %+v, want one episode", item)
	}
}

// checkSeasonPlaysInOrder: a season plays in episode order whatever order its
// episodes arrived in, without the one in a library the viewer can't open.
func checkSeasonPlaysInOrder(t *testing.T, pool *pgxpool.Pool, h *ItemsHandler, series, season string, tv, hidden int) {
	t.Helper()
	jellyfin12Exec(t, pool, `INSERT INTO episodes (content_id, series_id, season_id, season_number, episode_number, title, overview, runtime, still_path, imdb_id, tmdb_id, tvdb_id) VALUES
		($1, $3, $4, 1, 4, 'Four', '', 0, '', '', '', ''), ($2, $3, $4, 1, 1, 'One', '', 0, '', '', '', '')`, season+"e4", season+"e1", series, season)
	jellyfin12Exec(t, pool, `INSERT INTO episode_libraries (episode_id, media_folder_id) VALUES ($1, $3), ($2, $4)`, season+"e4", season+"e1", hidden, tv)
	seedEpisodeFiles(t, pool, series)
	seasonLeaves, err := h.collectionSeasonEpisodeIDs(t.Context(), &Session{}, []string{season})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := seasonLeaves[season], []string{season + "e1", season + "e2", season + "e3"}; !slices.Equal(got, want) {
		t.Errorf("season episodes = %v, want %v", got, want)
	}
}

// seedEpisodeFiles gives every episode of the series that is in a library a
// present file there.
func seedEpisodeFiles(t *testing.T, pool *pgxpool.Pool, series ...string) {
	t.Helper()
	jellyfin12Exec(t, pool, `INSERT INTO media_files (content_id, episode_id, media_folder_id, file_path)
		SELECT e.series_id, e.content_id, el.media_folder_id, e.content_id || '.mkv'
		FROM episode_libraries el JOIN episodes e ON e.content_id = el.episode_id
		WHERE e.series_id = ANY($1) AND NOT EXISTS (SELECT 1 FROM media_files mf WHERE mf.episode_id = e.content_id)`, series)
}
