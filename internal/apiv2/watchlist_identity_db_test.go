package apiv2

import (
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/auth"
	mediacatalog "github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/metadata/tmdb"
	"github.com/Silo-Server/silo-server/internal/requests"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
	"github.com/Silo-Server/silo-server/internal/watchlist"
)

// A library item can carry only an IMDb or TVDB ID. A title added from a
// request card lands on that item, so the card must read as listed and its
// removal must find the item through the same IDs.
func TestLibraryWatchlistItemWithoutTMDBIDDB(t *testing.T) {
	pool := viewerAccessTestPool(t)
	suffix := strconv.FormatInt(time.Now().UnixNano(), 10)
	var user int
	if err := pool.QueryRow(t.Context(), `INSERT INTO users (username,email,password_hash,role,permissions) VALUES ($1::text, $1::text || '@example.test','h','user','{}') RETURNING id`, "no-tmdb-"+suffix).Scan(&user); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { mustExec(t, pool, `DELETE FROM users WHERE id=$1`, user) })
	ctx := apimw.SetProfileID(apimw.SetClaims(t.Context(), &auth.Claims{UserID: user}), "viewer")
	stores, store := withdrawalStores(t, pgstore.NewPostgresProvider(pool), user, "postgres")
	items := mediacatalog.NewItemRepository(pool)
	h := handlers.NewPersonalDataHandler(stores, items)
	h.SetWatchlistTitles(watchlist.NewTitles(pool, items, stores, nil, nil))
	folder := seedLibrary(t, pool, "no-tmdb-"+suffix)
	for i, tc := range []struct{ mediaType, imdb, tvdb string }{
		{mediaType: "movie", imdb: "tt" + strconv.Itoa(750000000+user*10)},
		{mediaType: "series", tvdb: strconv.Itoa(750000001 + user*10)},
	} {
		t.Run(tc.mediaType, func(t *testing.T) {
			item, id := tc.mediaType+":no-tmdb-"+suffix, 750000000+user*10+i
			mustExec(t, pool, `INSERT INTO media_items(content_id,type,title,imdb_id,tvdb_id) VALUES($1,$2,'Title',$3,$4)`, item, tc.mediaType, tc.imdb, tc.tvdb)
			t.Cleanup(func() { mustExec(t, pool, `DELETE FROM media_items WHERE content_id=$1`, item) })
			mustExec(t, pool, `INSERT INTO media_item_libraries(content_id,media_folder_id) VALUES($1,$2)`, item, folder)
			tvdb, _ := strconv.Atoi(tc.tvdb)
			detail := &tmdb.MediaDetail{ID: id, MediaType: tc.mediaType, Title: "Title", IMDbID: tc.imdb, TVDBID: tvdb}
			reqs := &fakeWatchlistRequests{details: map[int]*tmdb.MediaDetail{id: detail}}
			reg := Registry{deps: Dependencies{PersonalLists: h, WatchlistTitles: h, WatchlistRequests: reqs}}
			in := &WatchlistTitleInput{MediaType: tc.mediaType, TMDBID: id}
			// The card as a viewer limited below the item's quality gets it:
			// without its catalog item.
			listed := func() bool {
				cards := requestMediaResultsOf([]requests.MediaResult{{MediaType: requests.MediaType(tc.mediaType), TMDBID: id, IMDbID: tc.imdb, TVDBID: tvdb}})
				reg.markInWatchlist(ctx, watchlistMarksOf(cards))
				return cards[0].InWatchlist
			}

			added, err := reg.addWatchlistTitle(ctx, in)
			if err != nil {
				t.Fatal(err)
			}
			if string(added.Body.ItemID) != item {
				t.Fatalf("added to %q, want %s", added.Body.ItemID, item)
			}
			if !listed() {
				t.Error("card reads as off the watchlist after the add")
			}
			// While TMDB cannot answer the IDs, the removal must not claim
			// an entry it could not look for is gone.
			reqs.externalIDsErr = errors.New("tmdb is down")
			_, err = reg.deleteWatchlistTitle(ctx, in)
			if problem, ok := errors.AsType[*Problem](err); !ok || problem.Status != TypeDependencyUnavailable.Status {
				t.Errorf("delete without external ids = %v, want a dependency error", err)
			}
			reqs.externalIDsErr = nil
			if _, err := reg.deleteWatchlistTitle(ctx, in); err != nil {
				t.Fatal(err)
			}
			if on, err := store.InWatchlist(ctx, "viewer", item); err != nil || on || listed() {
				t.Errorf("after the delete: item listed %v, card listed %v, err %v", on, listed(), err)
			}
		})
	}
}
