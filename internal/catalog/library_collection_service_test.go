package catalog

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Silo-Server/silo-server/internal/collectionutil"
)

func TestFetchMDBListEntriesDoesNotDialPrivateHosts(t *testing.T) {
	t.Parallel()

	var hits atomic.Int32
	svc := NewLibraryCollectionService(nil, nil, nil, &http.Client{
		Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			hits.Add(1)
			return nil, errors.New("HTTP client must not be used for a rejected MDBList URL")
		}),
	})

	_, err := collectionutil.FetchMDBListEntries(context.Background(), svc.httpClient, []string{"http://127.0.0.1:8096/"}, 0, nil)
	if !errors.Is(err, collectionutil.ErrMDBListURL) {
		t.Fatalf("FetchMDBListEntries(loopback) = %v, want ErrMDBListURL", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("HTTP client was used %d times for a private URL", hits.Load())
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestLibraryCollectionSyncCountsDB(t *testing.T) {
	ctx := t.Context()
	opts := SyncCollectionOptions{SkipCollage: true}
	t.Run("TMDB", func(t *testing.T) {
		f := newLibraryReplaceItemsFixture(t)
		svc := NewLibraryCollectionService(f.repo, nil, nil, nil)
		for _, tc := range []struct {
			name           string
			titles         []string
			added, removed int
		}{
			{"initial", []string{"a", "b"}, 2, 0},
			{"unchanged", []string{"a", "b"}, 0, 0},
			{"reordered", []string{"b", "a"}, 0, 0},
			{"replaced one", []string{"b", "c"}, 1, 1},
			{"emptied", nil, 0, 2},
		} {
			var tally tmdbEntrySyncTally
			for i, title := range tc.titles {
				tally.matched = append(tally.matched, LibraryCollectionItemInput{MediaItemID: f.id(title), SourceRank: i + 1})
			}
			run, err := svc.recordTMDBEntrySync(ctx, f.collectionID, tally, len(tc.titles), syncTimestamp(), opts)
			if err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
			if run.ItemsMatched != len(tc.titles) || run.ItemsAdded != tc.added || run.ItemsRemoved != tc.removed {
				t.Errorf("%s: matched/added/removed = %d/%d/%d, want %d/%d/%d", tc.name, run.ItemsMatched, run.ItemsAdded, run.ItemsRemoved, len(tc.titles), tc.added, tc.removed)
			}
		}
	})
	t.Run("MDBList", func(t *testing.T) {
		f := newLibraryReplaceItemsFixture(t)
		f.replace(t, "a", "b")
		collection, err := f.repo.GetByID(ctx, f.collectionID)
		if err != nil {
			t.Fatal(err)
		}
		var entries []string
		for i, title := range []string{"b", "c"} {
			tmdbID := strconv.FormatInt(f.suffix+int64(i), 10)
			batchEquivExec(t, f.pool, `UPDATE media_items SET tmdb_id = $1 WHERE content_id = $2`, tmdbID, f.id(title))
			batchEquivExec(t, f.pool, `INSERT INTO media_item_libraries(content_id, media_folder_id) VALUES($1, $2)`, f.id(title), collection.LibraryIDs[0])
			entries = append(entries, fmt.Sprintf(`{"id":%s,"mediatype":"movie"}`, tmdbID))
		}
		var feed string
		client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			body := strings.NewReader(feed)
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(body)}, nil
		})}
		svc := NewLibraryCollectionService(f.repo, NewItemRepository(f.pool), NewLibraryItemRepository(f.pool), client)
		// Replace a with c, then remove c while retaining b.
		for _, tc := range []struct {
			items []string
			added int
		}{
			{entries, 1},
			{entries[:1], 0},
		} {
			feed = "[" + strings.Join(tc.items, ",") + "]"
			run, err := svc.syncMDBListCollection(ctx, collection, []string{"https://mdblist.com/lists/example/watchlist"}, nil, opts)
			if err != nil {
				t.Fatal(err)
			}
			if run.ItemsMatched != len(tc.items) || run.ItemsAdded != tc.added || run.ItemsRemoved != 1 {
				t.Errorf("matched/added/removed = %d/%d/%d, want %d/%d/1", run.ItemsMatched, run.ItemsAdded, run.ItemsRemoved, len(tc.items), tc.added)
			}
		}
	})
}
