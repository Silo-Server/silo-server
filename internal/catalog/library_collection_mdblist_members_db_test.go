package catalog

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/collectionutil"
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
// API, in list order. Each is found by its show's TMDB ID and TMDB numbers;
// one the library doesn't have (its episode has no file there) is left out.
func TestSyncMDBListCollectionStoresEpisodesAndSeasonsDB(t *testing.T) {
	ctx := context.Background()
	pool := newTestPool(t)
	prefix := fmt.Sprintf("mdblist-members-%d", time.Now().UnixNano())
	series, season1, season2 := prefix+"-series", prefix+"-s1", prefix+"-s2"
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
		{`INSERT INTO seasons (content_id, series_id, season_number) VALUES ($1, $3, 1), ($2, $3, 2)`, []any{season1, season2, series}},
		{`INSERT INTO episodes (content_id, series_id, season_id, season_number, episode_number, title)
		  VALUES ($1, $3, $4, 1, 2, 'Two'), ($2, $3, $4, 1, 3, 'Three'), ($5, $3, $6, 2, 1, 'Opener')`, []any{inLibrary, missing, series, season1, prefix + "-s2e1", season2}},
		{`INSERT INTO episode_libraries (episode_id, media_folder_id) VALUES ($1, $3), ($2, $3)`, []any{inLibrary, prefix + "-s2e1", tv}},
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
	svc.MDBList = fakeMDBListReader{entries: []collectionutil.MDBListEntry{
		{Rank: 1, MediaType: "season", Season: &collectionutil.MDBListSeason{ShowTMDBID: show, Season: 2}},
		{Rank: 2, MediaType: "episode", Episode: &collectionutil.MDBListEpisode{ShowTMDBID: show, Season: 1, Episode: 3}},
		{Rank: 3, MediaType: "episode", Episode: &collectionutil.MDBListEpisode{ShowTMDBID: show, Season: 1, Episode: 2}},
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
