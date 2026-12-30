package catalog

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/collectionutil"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

// fakeMDBListReader answers every list with entries, as the MDBList API with
// the server's key does.
type fakeMDBListReader struct{ entries []collectionutil.MDBListEntry }

func (fakeMDBListReader) Configured() bool { return true }

func (f fakeMDBListReader) ListItems(context.Context, collectionutil.MDBListRef, int) ([]collectionutil.MDBListEntry, error) {
	return f.entries, nil
}

// An MDBList list of episodes and seasons, which the public feed answers
// empty, fills its collection with those episodes and seasons through the
// API, in list order. Each is found by its own TMDB ID, which holds where the
// library numbers it differently from TMDB, or else by its show's TMDB ID and
// TMDB numbers, unless the one at those numbers has another TMDB ID; one the
// library doesn't have (its episode has no file there) is left out.
func TestSyncMDBListCollectionStoresEpisodesAndSeasonsDB(t *testing.T) {
	ctx := context.Background()
	pool := newTestPool(t)
	prefix := fmt.Sprintf("mdblist-members-%d", time.Now().UnixNano())
	series, season1, season2, season3 := prefix+"-series", prefix+"-s1", prefix+"-s2", prefix+"-s3"
	inLibrary, missing := prefix+"-s1e2", prefix+"-s1e3"
	show := int(time.Now().UnixNano() % 1_000_000_000)
	tmdbID := strconv.Itoa(show)

	var tv int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('series', $1, true) RETURNING id`, prefix).Scan(&tv); err != nil {
		t.Fatalf("seed library: %v", err)
	}
	t.Cleanup(func() {
		cleanup := context.Background()
		_, _ = pool.Exec(cleanup, `DELETE FROM library_collections WHERE slug = $1`, prefix)
		_, _ = pool.Exec(cleanup, `DELETE FROM media_items WHERE content_id = $1`, series)
		_, _ = pool.Exec(cleanup, `DELETE FROM media_folders WHERE id = $1`, tv)
	})
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO media_items (content_id, type, title, status, tmdb_id, genres) VALUES ($1, 'series', 'Show', 'matched', $2, '{}'::text[])`, []any{series, tmdbID}},
		{`INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, []any{series, tv}},
		{`INSERT INTO seasons (content_id, series_id, season_number, tmdb_id) VALUES ($1, $3, 1, ''), ($2, $3, 2, $4), ($5, $3, 3, $6)`, []any{season1, season2, series, tmdbID + "02", season3, tmdbID + "03"}},
		{`INSERT INTO episodes (content_id, series_id, season_id, season_number, episode_number, title, tmdb_id)
		  VALUES ($1, $3, $4, 1, 2, 'Two', $7), ($2, $3, $4, 1, 3, 'Three', ''), ($5, $3, $6, 2, 1, 'Opener', ''),
		         ($8, $3, $6, 2, 2, 'Second', $9), ($10, $3, $11, 3, 1, 'Third Opener', '')`,
			[]any{inLibrary, missing, series, season1, prefix + "-s2e1", season2, tmdbID + "0102", prefix + "-s2e2", tmdbID + "0202", prefix + "-s3e1", season3}},
		{`INSERT INTO episode_libraries (episode_id, media_folder_id) VALUES ($1, $3), ($2, $3), ($4, $3), ($5, $3)`, []any{inLibrary, prefix + "-s2e1", tv, prefix + "-s2e2", prefix + "-s3e1"}},
	} {
		if _, err := pool.Exec(ctx, q.sql, q.args...); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}

	collections := NewLibraryCollectionRepository(pool)
	config, _ := json.Marshal(map[string]string{"mode": "mdblist_json", "url": "https://mdblist.com/lists/alice/holiday-episodes"})
	collection, err := collections.Create(ctx, CreateLibraryCollectionInput{
		LibraryID: tv, LibraryIDs: []int{tv}, Slug: prefix, Title: "Holiday", CollectionType: "mdblist",
		SourceURL: "https://mdblist.com/lists/alice/holiday-episodes", SourceConfig: config,
	})
	if err != nil {
		t.Fatalf("create collection: %v", err)
	}

	emptyFeed := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`[]`)), Header: http.Header{}}, nil
	})}
	svc := NewLibraryCollectionService(collections, NewItemRepository(pool), NewLibraryItemRepository(pool), emptyFeed)
	// TMDB numbers the season and the episode in it differently from the
	// library, which only their TMDB IDs bridge.
	tmdbEpisode, _ := strconv.Atoi(tmdbID + "0102")
	tmdbSeason, _ := strconv.Atoi(tmdbID + "02")
	svc.MDBList = fakeMDBListReader{entries: []collectionutil.MDBListEntry{
		{Rank: 1, MediaType: "season", Season: &collectionutil.MDBListSeason{TMDBID: tmdbSeason, ShowTMDBID: show, Season: 7}},
		{Rank: 2, MediaType: "episode", Episode: &collectionutil.MDBListEpisode{ShowTMDBID: show, Season: 1, Episode: 3}},
		{Rank: 3, MediaType: "episode", Episode: &collectionutil.MDBListEpisode{TMDBID: tmdbEpisode, ShowTMDBID: show, Season: 1, Episode: 9}},
		// The library's S2E2 and season 3 are other TMDB episodes and
		// seasons than these, so their numbers don't match them.
		{Rank: 4, MediaType: "episode", Episode: &collectionutil.MDBListEpisode{TMDBID: tmdbEpisode + 7, ShowTMDBID: show, Season: 2, Episode: 2}},
		{Rank: 5, MediaType: "season", Season: &collectionutil.MDBListSeason{TMDBID: tmdbSeason + 7, ShowTMDBID: show, Season: 3}},
	}}
	if _, err := svc.SyncCollection(ctx, collection.ID); err != nil {
		t.Fatalf("sync: %v", err)
	}

	items, err := collections.ListItems(ctx, collection.ID)
	if err != nil {
		t.Fatalf("list items: %v", err)
	}
	got := make([]string, 0, len(items))
	for _, item := range items {
		got = append(got, item.Kind+":"+item.MediaItemID)
	}
	if want := []string{"season:" + season2, "episode:" + inLibrary}; !slices.Equal(got, want) {
		t.Fatalf("members = %v, want %v", got, want)
	}
}

// A collection's episode and season members count toward its card's item
// count, stored and per viewer, and lend its collage their posters: an
// episode while it has a file in some library, a season while one of its
// episodes does, and for a viewer only those of a series they can open.
func TestLibraryCollectionCardIncludesEpisodeAndSeasonMembersDB(t *testing.T) {
	ctx := context.Background()
	pool := newTestPool(t)
	prefix := fmt.Sprintf("collection-member-counts-%d", time.Now().UnixNano())
	series, hiddenSeries := prefix+"-series", prefix+"-hidden"
	season, emptySeason := prefix+"-s1", prefix+"-s2"
	episode, hiddenEpisode := prefix+"-s1e1", prefix+"-hidden-s1e1"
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
		{`INSERT INTO media_items (content_id, type, title, status, genres, poster_path) VALUES ($1, 'series', 'Show', 'matched', '{}'::text[], 'show.jpg'), ($2, 'series', 'Hidden', 'matched', '{}'::text[], 'hidden.jpg')`, []any{series, hiddenSeries}},
		{`INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2), ($3, $4)`, []any{series, tv, hiddenSeries, hidden}},
		{`INSERT INTO seasons (content_id, series_id, season_number) VALUES ($1, $3, 1), ($2, $3, 2)`, []any{season, emptySeason, series}},
		{`INSERT INTO episodes (content_id, series_id, season_id, season_number, episode_number, title) VALUES ($1, $2, $3, 1, 1, 'One')`, []any{episode, series, season}},
		{`INSERT INTO episodes (content_id, series_id, season_number, episode_number, title) VALUES ($1, $2, 1, 1, 'Hidden One')`, []any{hiddenEpisode, hiddenSeries}},
		{`INSERT INTO episode_libraries (episode_id, media_folder_id) VALUES ($1, $2), ($3, $4)`, []any{episode, tv, hiddenEpisode, hidden}},
	} {
		if _, err := pool.Exec(ctx, q.sql, q.args...); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}

	repo := NewLibraryCollectionRepository(pool)
	c, err := repo.Create(ctx, CreateLibraryCollectionInput{LibraryID: tv, LibraryIDs: []int{tv, hidden},
		Slug: prefix, Title: "Holiday", CollectionType: "mdblist", Visibility: "visible"})
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.ReplaceItems(ctx, c.ID, []LibraryCollectionItemInput{
		{MediaItemID: episode, Kind: CollectionMemberEpisode},
		{MediaItemID: hiddenEpisode, Kind: CollectionMemberEpisode},
		{MediaItemID: season, Kind: CollectionMemberSeason},
		{MediaItemID: emptySeason, Kind: CollectionMemberSeason},
	}); err != nil {
		t.Fatal(err)
	}

	stored, err := repo.GetByID(ctx, c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.ItemCount != 3 {
		t.Errorf("stored count = %d, want 3 (the season with no episode on disk left out)", stored.ItemCount)
	}
	listed, err := repo.ListAll(ctx, &tv, ListLibraryCollectionsOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(listed) != 1 || listed[0].ItemCount != 3 {
		t.Errorf("listed collections = %+v, want one with 3 items", listed)
	}
	counts, err := repo.ViewerCollectionCounts(ctx, []*models.LibraryCollection{stored}, AccessFilter{AllowedLibraryIDs: []int{tv}})
	if err != nil {
		t.Fatal(err)
	}
	if got := counts[c.ID]; got.Count != 2 {
		t.Errorf("viewer count = %+v, want 2", got)
	}
	// The series are unrated, so a rating ceiling that hides unrated titles
	// hides their episodes and seasons too.
	counts, err = repo.ViewerCollectionCounts(ctx, []*models.LibraryCollection{stored}, AccessFilter{MaturityLimits: access.MaturityLimits{MaxContentRating: "PG-13"}})
	if err != nil {
		t.Fatal(err)
	}
	if got := counts[c.ID]; got.Count != 0 || !got.HidesMembers {
		t.Errorf("rating-limited count = %+v, want 0 with members hidden", got)
	}

	// The episode and its season share the series poster, shown once.
	sources, err := repo.ListCollectionCollageSources(ctx, []string{c.ID}, AccessFilter{AllowedLibraryIDs: []int{tv}})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := sources[c.ID], []string{"show.jpg"}; !slices.Equal(got, want) {
		t.Errorf("collage sources = %v, want %v", got, want)
	}
}

// A collage draws from the first members with a poster, titles, episodes and
// seasons alike in collection order, however many without one come before.
func TestCollectionCollageSkipsMembersWithoutPostersDB(t *testing.T) {
	ctx := context.Background()
	pool := newTestPool(t)
	prefix := fmt.Sprintf("collage-posterless-%d", time.Now().UnixNano())
	blank, shown, movie := prefix+"-blank", prefix+"-shown", prefix+"-movie"
	var library int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('mixed', $1, true) RETURNING id`, prefix).Scan(&library); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup := context.Background()
		_, _ = pool.Exec(cleanup, `DELETE FROM library_collections WHERE slug = $1`, prefix)
		_, _ = pool.Exec(cleanup, `DELETE FROM media_items WHERE content_id = ANY($1)`, []string{blank, shown, movie})
		_, _ = pool.Exec(cleanup, `DELETE FROM media_folders WHERE id = $1`, library)
	})
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO media_items (content_id, type, title, poster_path) VALUES ($1, 'series', 'Blank', ''), ($2, 'series', 'Shown', 'show.jpg'), ($3, 'movie', 'Movie', 'movie.jpg')`, []any{blank, shown, movie}},
		{`INSERT INTO media_item_libraries (content_id, media_folder_id) SELECT unnest($1::text[]), $2`, []any{[]string{blank, shown, movie}, library}},
		{`INSERT INTO seasons (content_id, series_id, season_number, poster_path)
		  SELECT series || '-s' || n, series, n, CASE WHEN series = $2 THEN 'season-' || n || '.jpg' ELSE '' END
		  FROM unnest(ARRAY[$1, $2]::text[]) series, generate_series(1, $3) n`, []any{blank, shown, collageSourceWindow + 1}},
		{`INSERT INTO episodes (content_id, series_id, season_id, season_number, episode_number, title)
		  SELECT content_id || 'e1', series_id, content_id, season_number, 1, 'One' FROM seasons WHERE series_id = ANY($1)`, []any{[]string{blank, shown}}},
		{`INSERT INTO episode_libraries (episode_id, media_folder_id) SELECT content_id, $2 FROM episodes WHERE series_id = ANY($1)`, []any{[]string{blank, shown}, library}},
	} {
		if _, err := pool.Exec(ctx, q.sql, q.args...); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	repo := NewLibraryCollectionRepository(pool)
	c, err := repo.Create(ctx, CreateLibraryCollectionInput{LibraryID: library, LibraryIDs: []int{library}, Slug: prefix, Title: "Holiday", CollectionType: "mdblist"})
	if err != nil {
		t.Fatal(err)
	}
	var members []LibraryCollectionItemInput
	add := func(id, kind string) {
		members = append(members, LibraryCollectionItemInput{MediaItemID: id, Kind: kind, Position: len(members)})
	}
	for n := 1; n <= collageSourceWindow+1; n++ {
		season := fmt.Sprintf("%s-s%d", blank, n)
		add(season, CollectionMemberSeason)
		add(season+"e1", CollectionMemberEpisode)
	}
	add(shown+"-s3", CollectionMemberSeason)
	add(movie, "")
	add(shown+"-s2e1", CollectionMemberEpisode)
	add(shown+"-s1", CollectionMemberSeason)
	if err := repo.ReplaceItems(ctx, c.ID, members); err != nil {
		t.Fatal(err)
	}
	sources, err := repo.ListCollectionCollageSources(ctx, []string{c.ID}, AccessFilter{AllowedLibraryIDs: []int{library}})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := sources[c.ID], []string{"season-3.jpg", "movie.jpg", "season-2.jpg", "season-1.jpg"}; !slices.Equal(got, want) {
		t.Errorf("collage sources = %v, want %v", got, want)
	}

	// Episodes sharing one poster can fill the first window; the collage still
	// finds the posters behind them, and a collection beside it is unaffected.
	if _, err := pool.Exec(ctx, `
		WITH added AS (
			INSERT INTO episodes (content_id, series_id, season_id, season_number, episode_number, title)
			SELECT s.content_id || 'e' || n, s.series_id, s.content_id, s.season_number, n, 'Episode'
			FROM seasons s, generate_series(2, $2) n WHERE s.content_id = $1
			RETURNING content_id)
		INSERT INTO episode_libraries (episode_id, media_folder_id) SELECT content_id, $3 FROM added`,
		shown+"-s1", 2*collageSourceWindow, library); err != nil {
		t.Fatal(err)
	}
	repeats, err := repo.Create(ctx, CreateLibraryCollectionInput{LibraryID: library, LibraryIDs: []int{library}, Slug: prefix + "-repeats", Title: "One season", CollectionType: "mdblist"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Delete(context.Background(), repeats.ID) })
	members = nil
	for n := 1; n <= 2*collageSourceWindow; n++ {
		add(fmt.Sprintf("%s-s1e%d", shown, n), CollectionMemberEpisode)
	}
	add(movie, "")
	add(shown+"-s2", CollectionMemberSeason)
	add(shown+"-s3e1", CollectionMemberEpisode)
	add(shown+"-s4", CollectionMemberSeason)
	if err := repo.ReplaceItems(ctx, repeats.ID, members); err != nil {
		t.Fatal(err)
	}
	sources, err = repo.ListCollectionCollageSources(ctx, []string{c.ID, repeats.ID}, AccessFilter{AllowedLibraryIDs: []int{library}})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := sources[repeats.ID], []string{"season-1.jpg", "movie.jpg", "season-2.jpg", "season-3.jpg"}; !slices.Equal(got, want) {
		t.Errorf("collage sources behind repeats = %v, want %v", got, want)
	}
	if got, want := sources[c.ID], []string{"season-3.jpg", "movie.jpg", "season-2.jpg", "season-1.jpg"}; !slices.Equal(got, want) {
		t.Errorf("collage sources beside repeats = %v, want %v", got, want)
	}
}

// The catalog pages a collection's episode and season members with its
// titles, in curated order and under a sort alike, as the web collection
// page and Jellyfin's resolved order read them, and lists them for shuffle,
// leaving out an episode of a series the viewer can't open. A Series scope
// keeps them, as a Movies scope leaves them out.
func TestLibraryCollectionCatalogPagesEpisodeAndSeasonMembersDB(t *testing.T) {
	ctx := context.Background()
	pool := newTestPool(t)
	prefix := fmt.Sprintf("collection-member-pages-%d", time.Now().UnixNano())
	movie, series, hiddenSeries := prefix+"-movie", prefix+"-series", prefix+"-hidden"
	season, episode, hiddenEpisode := prefix+"-s1", prefix+"-s1e2", prefix+"-hidden-s1e1"
	// A specials season with no title of its own is named as everywhere else.
	specials, special := prefix+"-s0", prefix+"-s0e1"
	var movies, tv, hidden int
	for name, id := range map[string]*int{prefix + "-movies": &movies, prefix: &tv, prefix + "-hidden": &hidden} {
		if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('series', $1, true) RETURNING id`, name).Scan(id); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		cleanup := context.Background()
		_, _ = pool.Exec(cleanup, `DELETE FROM library_collections WHERE slug = $1`, prefix)
		_, _ = pool.Exec(cleanup, `DELETE FROM media_items WHERE content_id = ANY($1)`, []string{movie, series, hiddenSeries})
		_, _ = pool.Exec(cleanup, `DELETE FROM media_folders WHERE id = ANY($1)`, []int{movies, tv, hidden})
	})
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO media_items (content_id, type, title, status, genres) VALUES ($1, 'movie', 'Alpha Movie', 'matched', '{}'::text[]), ($2, 'series', 'Show', 'matched', '{}'::text[]), ($3, 'series', 'Hidden', 'matched', '{}'::text[])`, []any{movie, series, hiddenSeries}},
		{`INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2), ($3, $4), ($5, $6)`, []any{movie, movies, series, tv, hiddenSeries, hidden}},
		{`INSERT INTO seasons (content_id, series_id, season_number, title, overview_language) VALUES ($1, $2, 1, 'Season 1', ''), ($3, $2, 0, NULL, 'fr')`, []any{season, series, specials}},
		{`INSERT INTO episodes (content_id, series_id, season_id, season_number, episode_number, title) VALUES ($1, $2, $3, 1, 2, 'Two'), ($4, $2, $5, 0, 1, 'Special')`, []any{episode, series, season, special, specials}},
		{`INSERT INTO episodes (content_id, series_id, season_number, episode_number, title) VALUES ($1, $2, 1, 1, 'Hidden One')`, []any{hiddenEpisode, hiddenSeries}},
		{`INSERT INTO episode_libraries (episode_id, media_folder_id) VALUES ($1, $2), ($3, $4), ($5, $2)`, []any{episode, tv, hiddenEpisode, hidden, special}},
	} {
		if _, err := pool.Exec(ctx, q.sql, q.args...); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	repo := NewLibraryCollectionRepository(pool)
	c, err := repo.Create(ctx, CreateLibraryCollectionInput{LibraryID: tv, LibraryIDs: []int{movies, tv, hidden},
		Slug: prefix, Title: "Holiday", CollectionType: "mdblist", Visibility: "visible"})
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.ReplaceItems(ctx, c.ID, []LibraryCollectionItemInput{
		{MediaItemID: episode, Kind: CollectionMemberEpisode},
		{MediaItemID: hiddenEpisode, Kind: CollectionMemberEpisode},
		{MediaItemID: movie},
		{MediaItemID: season, Kind: CollectionMemberSeason},
		{MediaItemID: specials, Kind: CollectionMemberSeason},
	}); err != nil {
		t.Fatal(err)
	}

	viewer := AccessFilter{AllowedLibraryIDs: []int{movies, tv}}
	resolver := NewCatalogResolver(NewBrowseRepository(pool), NewItemRepository(pool))
	req := CatalogRequest{Source: CatalogSourceLibraryCollection, CollectionID: c.ID, CursorPaging: true, UseSourceOrder: true, Limit: 1}
	walkCollectionPages(t, resolver, req, viewer, []string{episode, movie, season, specials})
	sorted := req
	sorted.UseSourceOrder = false
	sorted.Query.Sort = QuerySort{Field: "title", Order: "asc"}
	walkCollectionPages(t, resolver, sorted, viewer, []string{movie, season, specials, episode})
	// A library's Series category (Roku, Android TV) keeps the episodes and
	// seasons, and its Movies category the movie alone.
	seriesScope := req
	seriesScope.Query.MediaScope = "series"
	walkCollectionPages(t, resolver, seriesScope, viewer, []string{episode, season, specials})
	movieScope := req
	movieScope.Query.MediaScope = "movie"
	walkCollectionPages(t, resolver, movieScope, viewer, []string{movie})

	ids, total, err := resolver.LibraryCollectionPage(ctx, c, viewer, QuerySort{Field: "title", Order: "asc"}, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{movie, season, specials, episode}; !slices.Equal(ids, want) || total != 4 {
		t.Errorf("collection page = %v (total %d), want %v (total 4)", ids, total, want)
	}

	// Shuffle reads the members it plays from here.
	_, members, err := resolver.CollectionMembers(ctx, CatalogSourceLibraryCollection, c.ID, viewer)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := contentIDsFromMediaItems(members), []string{episode, movie, season, specials}; !slices.Equal(got, want) {
		t.Fatalf("collection members = %v, want %v", got, want)
	}
	if got := members[3].Title; got != "Specials" {
		t.Errorf("specials member title = %q, want Specials", got)
	}
	if got := members[3].OverviewLanguage; got != "fr" {
		t.Errorf("specials member overview language = %q, want the season's own", got)
	}

	checkShuffleDuringSync(t, pool, c.ID, viewer, episode, season, movie)
	checkPageDuringSync(t, pool, c, viewer, episode, movie)
}

// checkPageDuringSync: a sync that swaps a collection's titles for episodes
// while its page is read leaves the page the old members or the new ones,
// never an empty collection that held neither.
func checkPageDuringSync(t *testing.T, pool *pgxpool.Pool, c *models.LibraryCollection, viewer AccessFilter, episode, movie string) {
	t.Helper()
	ctx := t.Context()
	repo := NewLibraryCollectionRepository(pool)
	if err := repo.ReplaceItems(ctx, c.ID, []LibraryCollectionItemInput{{MediaItemID: movie}}); err != nil {
		t.Fatal(err)
	}
	reader, sync := poolSyncingBefore(t, pool, "COUNT(", func() error {
		return repo.ReplaceItems(ctx, c.ID, []LibraryCollectionItemInput{{MediaItemID: episode, Kind: CollectionMemberEpisode}})
	})
	resolver := NewCatalogResolver(NewBrowseRepository(reader), NewItemRepository(reader))
	ids, total, err := resolver.LibraryCollectionPage(ctx, c, viewer, QuerySort{Field: "title", Order: "asc"}, 0, 0)
	if err != nil || sync.err != nil || sync.replace != nil {
		t.Fatalf("page read %v, sync %v, pending %t", err, sync.err, sync.replace != nil)
	}
	if total != 1 || (!slices.Equal(ids, []string{movie}) && !slices.Equal(ids, []string{episode})) {
		t.Errorf("page during a sync = %v (total %d), want the movie or the episode", ids, total)
	}
}

func checkShuffleDuringSync(t *testing.T, pool *pgxpool.Pool, id string, viewer AccessFilter, episode, season, movie string) {
	t.Helper()
	ctx := t.Context()
	repo := NewLibraryCollectionRepository(pool)
	// Replace one episode with two other members just as Shuffle reads
	// the visible items. A prefix of the new collection is never valid.
	if err := repo.ReplaceItems(ctx, id, []LibraryCollectionItemInput{{MediaItemID: episode, Kind: CollectionMemberEpisode}}); err != nil {
		t.Fatal(err)
	}
	reader, sync := poolSyncingBefore(t, pool, "cursor_membership", func() error {
		return repo.ReplaceItems(ctx, id, []LibraryCollectionItemInput{
			{MediaItemID: season, Kind: CollectionMemberSeason}, {MediaItemID: movie},
		})
	})
	resolver := NewCatalogResolver(NewBrowseRepository(reader), NewItemRepository(reader))
	_, members, err := resolver.CollectionMembers(ctx, CatalogSourceLibraryCollection, id, viewer)
	if err != nil || sync.err != nil || sync.replace != nil {
		t.Fatalf("shuffle read %v, sync %v, pending %t", err, sync.err, sync.replace != nil)
	}
	if got := contentIDsFromMediaItems(members); !slices.Equal(got, []string{episode}) && !slices.Equal(got, []string{season, movie}) {
		t.Errorf("shuffle read a partial collection: %v", got)
	}
}

// collectionSyncTracer runs replace once, just before the first query whose
// text contains before.
type collectionSyncTracer struct {
	before  string
	replace func() error
	err     error
}

func poolSyncingBefore(t *testing.T, pool *pgxpool.Pool, before string, replace func() error) (*pgxpool.Pool, *collectionSyncTracer) {
	t.Helper()
	cfg := pool.Config()
	sync := &collectionSyncTracer{before: before, replace: replace}
	cfg.ConnConfig.Tracer = sync
	reader, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(reader.Close)
	return reader, sync
}

func (tr *collectionSyncTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, q pgx.TraceQueryStartData) context.Context {
	if tr.replace != nil && strings.Contains(q.SQL, tr.before) {
		tr.err = tr.replace()
		tr.replace = nil
	}
	return ctx
}

func (*collectionSyncTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// A watched filter judges an episode member by the episode and a season
// member by its episodes, with or without a library's Series category.
func TestLibraryCollectionWatchedFilterJudgesEpisodeAndSeasonMembersDB(t *testing.T) {
	ctx := context.Background()
	pool := newTestPool(t)
	prefix := fmt.Sprintf("collection-member-watched-%d", time.Now().UnixNano())
	series, season, episode := prefix+"-series", prefix+"-s1", prefix+"-s1e1"
	var tv, userID int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('series', $1, true) RETURNING id`, prefix).Scan(&tv); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO users (username, role) VALUES ($1, 'user') RETURNING id`, prefix).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	profile := uuid.NewString()
	t.Cleanup(func() {
		cleanup := context.Background()
		_, _ = pool.Exec(cleanup, `DELETE FROM library_collections WHERE slug = $1`, prefix)
		_, _ = pool.Exec(cleanup, `DELETE FROM media_items WHERE content_id = $1`, series)
		_, _ = pool.Exec(cleanup, `DELETE FROM users WHERE id = $1`, userID)
		_, _ = pool.Exec(cleanup, `DELETE FROM media_folders WHERE id = $1`, tv)
	})
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO user_profiles (id, user_id, name) VALUES ($1, $2, 'p')`, []any{profile, userID}},
		{`INSERT INTO media_items (content_id, type, title, status, genres) VALUES ($1, 'series', 'Show', 'matched', '{}'::text[])`, []any{series}},
		{`INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, []any{series, tv}},
		{`INSERT INTO seasons (content_id, series_id, season_number, title) VALUES ($1, $2, 1, 'Season 1')`, []any{season, series}},
		{`INSERT INTO episodes (content_id, series_id, season_id, season_number, episode_number, title) VALUES ($1, $2, $3, 1, 1, 'One')`, []any{episode, series, season}},
		{`INSERT INTO episode_libraries (episode_id, media_folder_id) VALUES ($1, $2)`, []any{episode, tv}},
		{`INSERT INTO user_watch_history (id, user_id, profile_id, media_item_id, completed, watched_at) VALUES ($1 || '-h', $2, $3, $1, true, NOW() - INTERVAL '1 day')`, []any{episode, userID, profile}},
	} {
		if _, err := pool.Exec(ctx, q.sql, q.args...); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	repo := NewLibraryCollectionRepository(pool)
	c, err := repo.Create(ctx, CreateLibraryCollectionInput{LibraryID: tv, LibraryIDs: []int{tv},
		Slug: prefix, Title: "Watched", CollectionType: "mdblist", Visibility: "visible"})
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.ReplaceItems(ctx, c.ID, []LibraryCollectionItemInput{
		{MediaItemID: episode, Kind: CollectionMemberEpisode},
		{MediaItemID: season, Kind: CollectionMemberSeason},
	}); err != nil {
		t.Fatal(err)
	}

	viewer := AccessFilter{UserID: userID, ProfileID: profile, AllowedLibraryIDs: []int{tv}}
	resolver := NewCatalogResolver(NewBrowseRepository(pool), NewItemRepository(pool)).WithUserStoreProvider(pgstore.NewPostgresProvider(pool))
	for _, scope := range []string{"", "series"} {
		for watched, want := range map[bool][]string{true: {episode, season}, false: nil} {
			req := CatalogRequest{Source: CatalogSourceLibraryCollection, CollectionID: c.ID, CursorPaging: true, UseSourceOrder: true, Limit: 10}
			req.Query.MediaScope = scope
			req.Query.Match = "all"
			req.Query.Groups = []QueryGroup{{Match: "all", Rules: []QueryRule{{Field: "watched", Op: "is", Value: watched}}}}
			page, err := resolver.Resolve(ctx, req, viewer)
			if err != nil {
				t.Fatalf("scope %q watched %v: %v", scope, watched, err)
			}
			if got := contentIDsFromMediaItems(page.Items); !slices.Equal(got, want) {
				t.Errorf("scope %q watched %v = %v, want %v", scope, watched, got, want)
			}
		}
		// A season is last watched when one of its episodes was finished.
		req := CatalogRequest{Source: CatalogSourceLibraryCollection, CollectionID: c.ID, CursorPaging: true, UseSourceOrder: true, Limit: 10}
		req.Query.MediaScope = scope
		req.Query.Match = "all"
		req.Query.Groups = []QueryGroup{{Match: "all", Rules: []QueryRule{{Field: "last_watched", Op: "in_last", Value: "30d"}}}}
		page, err := resolver.Resolve(ctx, req, viewer)
		if err != nil {
			t.Fatalf("scope %q last watched: %v", scope, err)
		}
		if got, want := contentIDsFromMediaItems(page.Items), []string{episode, season}; !slices.Equal(got, want) {
			t.Errorf("scope %q watched in the last 30 days = %v, want %v", scope, got, want)
		}
	}
}

// Without a server MDBList key an episode list's feed answers empty, which
// says nothing about the list, so the sync ends in a warning naming the key
// and keeps a collection the key filled before, rather than emptying it or
// failing the import that runs the first sync.
func TestSyncMDBListWithoutKeyKeepsEpisodeMembersDB(t *testing.T) {
	ctx := context.Background()
	pool := newTestPool(t)
	prefix := fmt.Sprintf("mdblist-nokey-%d", time.Now().UnixNano())
	series, episode := prefix+"-series", prefix+"-s1e1"
	var tv int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('series', $1, true) RETURNING id`, prefix).Scan(&tv); err != nil {
		t.Fatalf("seed library: %v", err)
	}
	t.Cleanup(func() {
		cleanup := context.Background()
		_, _ = pool.Exec(cleanup, `DELETE FROM library_collections WHERE slug = $1`, prefix)
		_, _ = pool.Exec(cleanup, `DELETE FROM media_items WHERE content_id = $1`, series)
		_, _ = pool.Exec(cleanup, `DELETE FROM media_folders WHERE id = $1`, tv)
	})
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO media_items (content_id, type, title, status, genres) VALUES ($1, 'series', 'Show', 'matched', '{}'::text[])`, []any{series}},
		{`INSERT INTO episodes (content_id, series_id, season_number, episode_number, title) VALUES ($1, $2, 1, 1, 'One')`, []any{episode, series}},
	} {
		if _, err := pool.Exec(ctx, q.sql, q.args...); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	collections := NewLibraryCollectionRepository(pool)
	config, _ := json.Marshal(map[string]string{"mode": "mdblist_json", "url": "https://mdblist.com/lists/alice/holiday-episodes"})
	collection, err := collections.Create(ctx, CreateLibraryCollectionInput{
		LibraryID: tv, LibraryIDs: []int{tv}, Slug: prefix, Title: "Holiday", CollectionType: "mdblist",
		SourceURL: "https://mdblist.com/lists/alice/holiday-episodes", SourceConfig: config,
	})
	if err != nil {
		t.Fatalf("create collection: %v", err)
	}
	if err := collections.ReplaceItems(ctx, collection.ID, []LibraryCollectionItemInput{{MediaItemID: episode, Kind: CollectionMemberEpisode}}); err != nil {
		t.Fatalf("fill collection: %v", err)
	}

	emptyFeed := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`[]`)), Header: http.Header{}}, nil
	})}
	svc := NewLibraryCollectionService(collections, NewItemRepository(pool), NewLibraryItemRepository(pool), emptyFeed)
	run, err := svc.SyncCollection(ctx, collection.ID)
	if err != nil || run == nil || run.Status != "warning" || !strings.Contains(run.Message, "MDBList API key") {
		t.Fatalf("sync = %+v, %v; want a warning naming the MDBList API key", run, err)
	}
	items, err := collections.ListItems(ctx, collection.ID)
	if err != nil {
		t.Fatalf("list items: %v", err)
	}
	if len(items) != 1 || items[0].MediaItemID != episode {
		t.Fatalf("members = %+v, want the episode kept", items)
	}
}

// A file rule judges an episode member by the episode's files, a season
// member by its episodes' files and a title by its own, and only files in
// libraries the viewer may open count, as for a collection of titles alone.
// A file sort orders the members the same way.
func TestLibraryCollectionFileRulesJudgeEpisodeAndSeasonMembersDB(t *testing.T) {
	ctx := context.Background()
	pool := newTestPool(t)
	prefix := fmt.Sprintf("collection-member-files-%d", time.Now().UnixNano())
	movie, series := prefix+"-movie", prefix+"-series"
	season, seasonEpisode, episode := prefix+"-s1", prefix+"-s1e1", prefix+"-s2e1"
	var movies, other, tv, off int
	for name, id := range map[string]*int{prefix + "-movies": &movies, prefix + "-other": &other, prefix: &tv, prefix + "-off": &off} {
		if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('series', $1, true) RETURNING id`, name).Scan(id); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		cleanup := context.Background()
		_, _ = pool.Exec(cleanup, `DELETE FROM library_collections WHERE slug = $1`, prefix)
		_, _ = pool.Exec(cleanup, `DELETE FROM media_files WHERE media_folder_id = ANY($1)`, []int{movies, other, tv, off})
		_, _ = pool.Exec(cleanup, `DELETE FROM media_items WHERE content_id = ANY($1)`, []string{movie, series})
		_, _ = pool.Exec(cleanup, `DELETE FROM media_folders WHERE id = ANY($1)`, []int{movies, other, tv, off})
	})
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO media_items (content_id, type, title, status, genres) VALUES ($1, 'movie', 'A Movie', 'matched', '{}'::text[]), ($2, 'series', 'Show', 'matched', '{}'::text[])`, []any{movie, series}},
		{`INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2), ($1, $3), ($4, $5)`, []any{movie, movies, other, series, tv}},
		{`INSERT INTO seasons (content_id, series_id, season_number, title) VALUES ($1, $2, 1, 'Season 1'), ($3, $2, 2, 'Season 2')`, []any{season, series, prefix + "-s2"}},
		{`INSERT INTO episodes (content_id, series_id, season_id, season_number, episode_number, title) VALUES ($1, $2, $3, 1, 1, 'One'), ($4, $2, $5, 2, 1, 'Two')`, []any{seasonEpisode, series, season, episode, prefix + "-s2"}},
		{`INSERT INTO episode_libraries (episode_id, media_folder_id) VALUES ($1, $3), ($2, $3)`, []any{seasonEpisode, episode, tv}},
		// The movie is 720p where the viewer may watch it and 2160p only in a
		// library they can't open. The season's episode is 1080p, and the
		// episode member 2160p.
		{`INSERT INTO media_files (media_folder_id, file_path, file_size, content_id, resolution) VALUES ($1, $2, 1, $3, '720p'), ($4, $5, 1, $3, '2160p')`,
			[]any{movies, "/m/" + prefix + "-a.mkv", movie, other, "/o/" + prefix + "-b.mkv"}},
		{`INSERT INTO media_files (media_folder_id, file_path, file_size, content_id, episode_id, season_number, episode_number, resolution)
		  VALUES ($1, $2, 1, $3, $4, 1, 1, '1080p'), ($1, $5, 1, $3, $6, 2, 1, '2160p')`,
			[]any{tv, "/tv/" + prefix + "-s1e1.mkv", series, seasonEpisode, "/tv/" + prefix + "-s2e1.mkv", episode}},
		// Season 1 also has a 2160p episode that is in a library disabled for
		// the viewer too, which hides it everywhere.
		{`INSERT INTO episodes (content_id, series_id, season_id, season_number, episode_number, title) VALUES ($1, $2, $3, 1, 2, 'Hidden')`, []any{prefix + "-s1e2", series, season}},
		{`INSERT INTO episode_libraries (episode_id, media_folder_id) VALUES ($1, $2), ($1, $3)`, []any{prefix + "-s1e2", tv, off}},
		{`INSERT INTO media_files (media_folder_id, file_path, file_size, content_id, episode_id, season_number, episode_number, resolution)
		  VALUES ($1, $2, 1, $3, $4, 1, 2, '2160p')`, []any{tv, "/tv/" + prefix + "-s1e2.mkv", series, prefix + "-s1e2"}},
	} {
		if _, err := pool.Exec(ctx, q.sql, q.args...); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	repo := NewLibraryCollectionRepository(pool)
	c, err := repo.Create(ctx, CreateLibraryCollectionInput{LibraryID: tv, LibraryIDs: []int{movies, other, tv},
		Slug: prefix, Title: "Files", CollectionType: "mdblist", Visibility: "visible"})
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.ReplaceItems(ctx, c.ID, []LibraryCollectionItemInput{
		{MediaItemID: movie},
		{MediaItemID: season, Kind: CollectionMemberSeason},
		{MediaItemID: episode, Kind: CollectionMemberEpisode},
	}); err != nil {
		t.Fatal(err)
	}

	viewer := AccessFilter{AllowedLibraryIDs: []int{movies, tv}, DisabledLibraryIDs: []int{off}}
	resolver := NewCatalogResolver(NewBrowseRepository(pool), NewItemRepository(pool))
	for _, tc := range []struct {
		op, value string
		want      []string
	}{
		{"is", "2160p", []string{episode}},
		{"is", "1080p", []string{season}},
		{"is_not", "2160p", []string{movie, season}},
	} {
		req := CatalogRequest{Source: CatalogSourceLibraryCollection, CollectionID: c.ID, CursorPaging: true, UseSourceOrder: true, Limit: 10}
		req.Query.Match = "all"
		req.Query.Groups = []QueryGroup{{Match: "all", Rules: []QueryRule{{Field: "resolution", Op: tc.op, Value: tc.value}}}}
		page, err := resolver.Resolve(ctx, req, viewer)
		if err != nil {
			t.Fatalf("resolution %s %s: %v", tc.op, tc.value, err)
		}
		if got := contentIDsFromMediaItems(page.Items); !slices.Equal(got, tc.want) {
			t.Errorf("resolution %s %s = %v, want %v", tc.op, tc.value, got, tc.want)
		}
	}
	sorted := CatalogRequest{Source: CatalogSourceLibraryCollection, CollectionID: c.ID, CursorPaging: true, Limit: 1}
	sorted.Query.Sort = QuerySort{Field: "resolution", Order: "desc"}
	walkCollectionPages(t, resolver, sorted, viewer, []string{episode, season, movie})

	// Date rules compare each member's own date: the movie's release date and
	// the episode's air date. An undated season has no release date,
	// even when its series has a premiere.
	batchEquivExec(t, pool, `UPDATE media_items SET first_air_date = '2015-01-01' WHERE content_id = $1`, series)
	if _, err := pool.Exec(ctx, `UPDATE media_items SET release_date = '1999-05-01' WHERE content_id = $1`, movie); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE episodes SET air_date = '2021-12-24' WHERE content_id = $1`, episode); err != nil {
		t.Fatal(err)
	}
	if got := memberIDsMatching(t, resolver, c.ID, viewer, QueryRule{Field: "release_date", Op: "gt", Value: "2020-01-01"}); !slices.Equal(got, []string{episode}) {
		t.Errorf("release_date gt 2020-01-01 = %v, want %v", got, []string{episode})
	}
	if got := memberIDsMatching(t, resolver, c.ID, viewer, QueryRule{Field: "release_date", Op: "lt", Value: "2020-01-01"}); !slices.Equal(got, []string{movie}) {
		t.Errorf("release_date lt 2020-01-01 = %v, want %v", got, []string{movie})
	}
	checkSpannedEpisodeMemberFiles(t, pool, repo, resolver, c.ID, viewer, prefix, series, tv, episode)
}

// checkSpannedEpisodeMemberFiles makes the collection hold an episode served
// by a multi-episode file linked to linkedEpisode, the episode before it, and
// a season whose only episode that file serves from another season (an
// alternate order shows it there), and checks that file rules judge both
// members by that file, as playback serves it.
func checkSpannedEpisodeMemberFiles(t *testing.T, pool *pgxpool.Pool, repo *LibraryCollectionRepository, resolver *CatalogResolver, collectionID string, viewer AccessFilter, prefix, series string, library int, linkedEpisode string) {
	t.Helper()
	ctx := context.Background()
	spanned := prefix + "-s2e2"
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO episodes (content_id, series_id, season_id, season_number, episode_number, title) VALUES ($1, $2, $3, 2, 2, 'Two, part 2')`, []any{spanned, series, prefix + "-s2"}},
		{`INSERT INTO episode_libraries (episode_id, media_folder_id) VALUES ($1, $2)`, []any{spanned, library}},
		{`INSERT INTO seasons (content_id, series_id, season_number, title) VALUES ($1, $2, 3, 'Season 3')`, []any{prefix + "-s3", series}},
		{`INSERT INTO episodes (content_id, series_id, season_id, season_number, episode_number, file_season_number, file_episode_number, title)
		  VALUES ($1, $2, $3, 3, 1, 2, 3, 'Two, part 3')`, []any{prefix + "-s3e1", series, prefix + "-s3"}},
		{`INSERT INTO episode_libraries (episode_id, media_folder_id) VALUES ($1, $2)`, []any{prefix + "-s3e1", library}},
		{`UPDATE media_files SET multi_episode_start = 1, multi_episode_end = 3 WHERE episode_id = $1`, []any{linkedEpisode}},
	} {
		if _, err := pool.Exec(ctx, q.sql, q.args...); err != nil {
			t.Fatalf("seed span: %v", err)
		}
	}
	if err := repo.ReplaceItems(ctx, collectionID, []LibraryCollectionItemInput{
		{MediaItemID: spanned, Kind: CollectionMemberEpisode},
		{MediaItemID: prefix + "-s3", Kind: CollectionMemberSeason},
	}); err != nil {
		t.Fatal(err)
	}
	if got := memberIDsMatching(t, resolver, collectionID, viewer, QueryRule{Field: "resolution", Op: "is", Value: "2160p"}); !slices.Equal(got, []string{spanned, prefix + "-s3"}) {
		t.Errorf("resolution is 2160p on spanned members = %v, want %v", got, []string{spanned, prefix + "-s3"})
	}
	req, err := ParseCatalogRequest(url.Values{"source": {"library_collection"}, "collection_id": {collectionID}, "type": {"episode"}})
	if err != nil {
		t.Fatal(err)
	}
	req.CursorPaging = true
	req.Query.Groups = []QueryGroup{
		{Match: "all", Rules: []QueryRule{{Field: "resolution", Op: "is", Value: "2160p"}}},
	}
	if err := req.ValidateQueryDefinition(); err != nil {
		t.Fatal(err)
	}
	page, err := resolver.Resolve(ctx, req, viewer)
	if err != nil {
		t.Fatal(err)
	}
	if got := contentIDsFromMediaItems(page.Items); !slices.Equal(got, []string{spanned}) {
		t.Errorf("2160p episode members = %v, want only %s", got, spanned)
	}

	// Once the spanned episode is also in a library the viewer turned off,
	// its file no longer counts for the season, which stays visible through
	// another 1080p episode.
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO episodes (content_id, series_id, season_id, season_number, episode_number, title) VALUES ($1, $2, $3, 3, 2, 'Three, two')`, []any{prefix + "-s3e2", series, prefix + "-s3"}},
		{`INSERT INTO episode_libraries (episode_id, media_folder_id) VALUES ($1, $2), ($3, $4)`, []any{prefix + "-s3e2", library, prefix + "-s3e1", viewer.DisabledLibraryIDs[0]}},
		{`INSERT INTO media_files (media_folder_id, file_path, file_size, content_id, episode_id, season_number, episode_number, resolution)
		  VALUES ($1, $2, 1, $3, $4, 3, 2, '1080p')`, []any{library, "/tv/" + prefix + "-s3e2.mkv", series, prefix + "-s3e2"}},
	} {
		if _, err := pool.Exec(ctx, q.sql, q.args...); err != nil {
			t.Fatalf("seed hidden span: %v", err)
		}
	}
	if got := memberIDsMatching(t, resolver, collectionID, viewer, QueryRule{Field: "resolution", Op: "is", Value: "2160p"}); !slices.Equal(got, []string{spanned}) {
		t.Errorf("resolution is 2160p with the spanned season episode hidden = %v, want %v", got, []string{spanned})
	}
}

// memberIDsMatching returns the collection's members, in source order, that
// rule keeps for viewer.
func memberIDsMatching(t *testing.T, resolver *CatalogResolver, collectionID string, viewer AccessFilter, rule QueryRule) []string {
	t.Helper()
	req := CatalogRequest{Source: CatalogSourceLibraryCollection, CollectionID: collectionID, CursorPaging: true, UseSourceOrder: true, Limit: 10}
	req.Query.Match = "all"
	req.Query.Groups = []QueryGroup{{Match: "all", Rules: []QueryRule{rule}}}
	page, err := resolver.Resolve(context.Background(), req, viewer)
	if err != nil {
		t.Fatalf("%s %s %s: %v", rule.Field, rule.Op, rule.Value, err)
	}
	return contentIDsFromMediaItems(page.Items)
}

// TestSeasonMemberKeepsASpanLinkedFromAHiddenEpisodeDB: a multi-episode file
// in a library the viewer may open, linked to an episode that is also in a
// library they turned off (a 4K copy, say), still serves the season's other
// episode it spans, so file rules judge both that episode and its season by it.
func TestSeasonMemberKeepsASpanLinkedFromAHiddenEpisodeDB(t *testing.T) {
	ctx := context.Background()
	pool := newTestPool(t)
	prefix := fmt.Sprintf("collection-member-hidden-span-%d", time.Now().UnixNano())
	series, season, linked, later := prefix+"-series", prefix+"-s1", prefix+"-s1e1", prefix+"-s1e2"
	var tv, off int
	for name, id := range map[string]*int{prefix: &tv, prefix + "-off": &off} {
		if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('series', $1, true) RETURNING id`, name).Scan(id); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		cleanup := context.Background()
		_, _ = pool.Exec(cleanup, `DELETE FROM library_collections WHERE slug = $1`, prefix)
		_, _ = pool.Exec(cleanup, `DELETE FROM media_files WHERE media_folder_id = ANY($1)`, []int{tv, off})
		_, _ = pool.Exec(cleanup, `DELETE FROM media_items WHERE content_id = $1`, series)
		_, _ = pool.Exec(cleanup, `DELETE FROM media_folders WHERE id = ANY($1)`, []int{tv, off})
	})
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO media_items (content_id, type, title, status, genres) VALUES ($1, 'series', 'Show', 'matched', '{}'::text[])`, []any{series}},
		{`INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, []any{series, tv}},
		{`INSERT INTO seasons (content_id, series_id, season_number, title) VALUES ($1, $2, 1, 'Season 1')`, []any{season, series}},
		{`INSERT INTO episodes (content_id, series_id, season_id, season_number, episode_number, title) VALUES ($1, $2, $3, 1, 1, 'One'), ($4, $2, $3, 1, 2, 'Two')`, []any{linked, series, season, later}},
		// The linked episode is also in a library the viewer turned off; the
		// later one only in the library they may open.
		{`INSERT INTO episode_libraries (episode_id, media_folder_id) VALUES ($1, $3), ($1, $4), ($2, $3)`, []any{linked, later, tv, off}},
		{`INSERT INTO media_files (media_folder_id, file_path, file_size, content_id, episode_id, season_number, episode_number, multi_episode_start, multi_episode_end, resolution)
		  VALUES ($1, $2, 1, $3, $4, 1, 1, 1, 2, '2160p')`, []any{tv, "/tv/" + prefix + "-s1e1-e2.mkv", series, linked}},
	} {
		if _, err := pool.Exec(ctx, q.sql, q.args...); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	repo := NewLibraryCollectionRepository(pool)
	c, err := repo.Create(ctx, CreateLibraryCollectionInput{LibraryID: tv, LibraryIDs: []int{tv},
		Slug: prefix, Title: "Hidden span", CollectionType: "mdblist", Visibility: "visible"})
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.ReplaceItems(ctx, c.ID, []LibraryCollectionItemInput{
		{MediaItemID: later, Kind: CollectionMemberEpisode},
		{MediaItemID: season, Kind: CollectionMemberSeason},
	}); err != nil {
		t.Fatal(err)
	}
	viewer := AccessFilter{AllowedLibraryIDs: []int{tv}, DisabledLibraryIDs: []int{off}}
	resolver := NewCatalogResolver(NewBrowseRepository(pool), NewItemRepository(pool))
	if got := memberIDsMatching(t, resolver, c.ID, viewer, QueryRule{Field: "resolution", Op: "is", Value: "2160p"}); !slices.Equal(got, []string{later, season}) {
		t.Errorf("resolution is 2160p = %v, want %v", got, []string{later, season})
	}
}

// A collection that hides watched titles hides the episodes and seasons the
// viewer finished and keeps the others, on its page, its card, shuffle, a Home
// row and the by-ID page alike. A TV channel following it reads its titles.
func TestHideWatchedCollectionJudgesEpisodeAndSeasonMembersDB(t *testing.T) {
	ctx := t.Context()
	pool := newTestPool(t)
	prefix := fmt.Sprintf("collection-member-hide-%d", time.Now().UnixNano())
	series, movie := prefix+"-series", prefix+"-movie"
	seen, seenEpisode, fresh, freshEpisode := prefix+"-s1", prefix+"-s1e1", prefix+"-s2", prefix+"-s2e1"
	profile := uuid.NewString()
	var tv, userID int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('mixed', $1, true) RETURNING id`, prefix).Scan(&tv); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO users (username, role) VALUES ($1, 'user') RETURNING id`, prefix).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup := context.Background()
		_, _ = pool.Exec(cleanup, `DELETE FROM library_collections WHERE slug = $1`, prefix)
		_, _ = pool.Exec(cleanup, `DELETE FROM media_items WHERE content_id = ANY($1)`, []string{series, movie})
		_, _ = pool.Exec(cleanup, `DELETE FROM users WHERE id = $1`, userID)
		_, _ = pool.Exec(cleanup, `DELETE FROM media_folders WHERE id = $1`, tv)
	})
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO user_profiles (id, user_id, name) VALUES ($1, $2, 'p')`, []any{profile, userID}},
		{`INSERT INTO media_items (content_id, type, title, status, genres) VALUES ($1, 'series', 'Show', 'matched', '{}'::text[]), ($2, 'movie', 'Movie', 'matched', '{}'::text[])`, []any{series, movie}},
		{`INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $3), ($2, $3)`, []any{series, movie, tv}},
		{`INSERT INTO seasons (content_id, series_id, season_number, title) VALUES ($1, $3, 1, 'Season 1'), ($2, $3, 2, 'Season 2')`, []any{seen, fresh, series}},
		{`INSERT INTO episodes (content_id, series_id, season_id, season_number, episode_number, title) VALUES ($1, $5, $2, 1, 1, 'One'), ($3, $5, $4, 2, 1, 'Two')`, []any{seenEpisode, seen, freshEpisode, fresh, series}},
		{`INSERT INTO episode_libraries (episode_id, media_folder_id) VALUES ($1, $3), ($2, $3)`, []any{seenEpisode, freshEpisode, tv}},
		{`INSERT INTO user_watch_history (id, user_id, profile_id, media_item_id, completed, watched_at) VALUES ($1 || '-h', $2, $3, $1, true, NOW())`, []any{seenEpisode, userID, profile}},
	} {
		if _, err := pool.Exec(ctx, q.sql, q.args...); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	repo := NewLibraryCollectionRepository(pool)
	c, err := repo.Create(ctx, CreateLibraryCollectionInput{LibraryID: tv, LibraryIDs: []int{tv},
		Slug: prefix, Title: "Holiday", CollectionType: "mdblist", Visibility: "visible", HideWatched: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.ReplaceItems(ctx, c.ID, []LibraryCollectionItemInput{
		{MediaItemID: seenEpisode, Kind: CollectionMemberEpisode},
		{MediaItemID: fresh, Kind: CollectionMemberSeason},
		{MediaItemID: seen, Kind: CollectionMemberSeason},
		{MediaItemID: movie},
		{MediaItemID: freshEpisode, Kind: CollectionMemberEpisode},
	}); err != nil {
		t.Fatal(err)
	}
	if c, err = repo.GetByID(ctx, c.ID); err != nil {
		t.Fatal(err)
	}

	want := []string{fresh, movie, freshEpisode}
	resolver := NewCatalogResolver(NewBrowseRepository(pool), NewItemRepository(pool)).WithUserStoreProvider(pgstore.NewPostgresProvider(pool))
	for name, viewer := range map[string]AccessFilter{
		"one library": {UserID: userID, ProfileID: profile, AllowedLibraryIDs: []int{tv}},
		"unlimited":   {UserID: userID, ProfileID: profile},
	} {
		t.Run(name, func(t *testing.T) {
			check := func(surface string, items []*models.MediaItem, err error, want []string) {
				t.Helper()
				if err != nil {
					t.Fatalf("%s: %v", surface, err)
				}
				if got := contentIDsFromMediaItems(items); !slices.Equal(got, want) {
					t.Errorf("%s = %v, want %v", surface, got, want)
				}
			}
			req := CatalogRequest{Source: CatalogSourceLibraryCollection, CollectionID: c.ID, CursorPaging: true, Limit: 1}
			walkCollectionPages(t, resolver, req, viewer, want)
			req.Query.Sort = QuerySort{Field: "title", Order: "asc"}
			walkCollectionPages(t, resolver, req, viewer, []string{movie, fresh, freshEpisode})

			_, members, err := resolver.CollectionMembers(ctx, CatalogSourceLibraryCollection, c.ID, viewer)
			check("shuffle members", members, err, want)
			display := LibraryCollectionDisplayFor(c, viewer)
			row, _, err := PreviewLibraryCollectionMembers(ctx, pool, c.ID, QueryDefinition{}, display, viewer, 10, false)
			check("Home row", row, err, want)
			page, err := NewItemRepository(pool).GetListedMembersByIDsWithAccess(ctx, []string{seenEpisode, fresh, seen, movie, freshEpisode}, viewer)
			if err == nil {
				page, err = FilterLibraryCollectionMembersByDisplayQuery(ctx, pool, c.ID, page, display, viewer)
			}
			slices.SortFunc(page, func(a, b *models.MediaItem) int {
				return slices.Index(want, a.ContentID) - slices.Index(want, b.ContentID)
			})
			check("by-ID page", page, err, want)
			counts, err := repo.ViewerCollectionCounts(ctx, []*models.LibraryCollection{c}, viewer)
			if err != nil || counts[c.ID].Count != len(want) {
				t.Errorf("card count = %+v err=%v, want %d", counts[c.ID], err, len(want))
			}
		})
	}
	if order, err := CollectionItemOrder(ctx, pool, c.ID, 10); err != nil || !slices.Equal(order, []string{movie}) {
		t.Errorf("TV channel order = %v err=%v, want the movie", order, err)
	}
}
