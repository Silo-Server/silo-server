package apiv2

import (
	"context"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/auth"
	mediacatalog "github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/requests"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
	"github.com/Silo-Server/silo-server/internal/watchlist"
)

// failedIDLookup is the requests service while TMDB is down.
type failedIDLookup struct {
	WatchlistRequestService
	lookups int
}

func (f *failedIDLookup) TitleExternalIDs(context.Context, requests.MediaType, int) (string, int, error) {
	f.lookups++
	return "", 0, errors.New("tmdb is down")
}

// A title delete needs TMDB only for a title no library item matches. While
// TMDB is down it still withdraws the request, and fails only when the
// watchlist lists an item without a TMDB ID, which may be the title.
func TestDeleteWatchlistTitleWhileTMDBIsDownDB(t *testing.T) {
	pool := viewerAccessTestPool(t)
	repo := requests.NewRepository(pool, nil)
	for _, backend := range []string{"postgres", "sqlite"} {
		t.Run(backend, func(t *testing.T) {
			suffix := strconv.FormatInt(time.Now().UnixNano(), 10)
			var user int
			if err := pool.QueryRow(t.Context(), `INSERT INTO users (username,email,password_hash,role,permissions) VALUES ($1::text, $1::text || '@example.test','h','user','{}') RETURNING id`, "tmdb-down-"+suffix).Scan(&user); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { mustExec(t, pool, `DELETE FROM users WHERE id=$1`, user) })
			ctx := apimw.SetProfileID(apimw.SetClaims(t.Context(), &auth.Claims{UserID: user}), "viewer")
			stores, store := withdrawalStores(t, pgstore.NewPostgresProvider(pool), user, backend)
			items := mediacatalog.NewItemRepository(pool)
			h := handlers.NewPersonalDataHandler(stores, items)
			h.SetWatchlistTitles(watchlist.NewTitles(pool, items, stores, nil, nil))
			service := requests.NewService(&enabledWithdrawalRepository{Repository: repo}, nil, nil)
			folder := seedLibrary(t, pool, "tmdb-down-"+suffix)
			seed := func(name, tmdb, imdb string) string {
				item := "movie:" + name + "-" + suffix
				mustExec(t, pool, `INSERT INTO media_items(content_id,type,title,tmdb_id,imdb_id) VALUES($1,'movie','Movie',$2,$3)`, item, tmdb, imdb)
				t.Cleanup(func() { mustExec(t, pool, `DELETE FROM media_items WHERE content_id=$1`, item) })
				mustExec(t, pool, `INSERT INTO media_item_libraries(content_id,media_folder_id) VALUES($1,$2)`, item, folder)
				return item
			}
			// Another listed title, whose TMDB ID rules it out.
			base := 770000000 + user*10
			if _, err := store.AddToWatchlist(ctx, "viewer", seed("other", strconv.Itoa(base), "tt"+strconv.Itoa(base))); err != nil {
				t.Fatal(err)
			}
			for i, tc := range []struct {
				name                       string
				inLibrary, noTMDB          bool
				listed, request, wantError bool
				wantLookups                int
			}{
				{name: "listed", inLibrary: true, listed: true},
				{name: "repeat", inLibrary: true},
				{name: "repeat with a leftover request", inLibrary: true, request: true},
				{name: "repeat outside the library", request: true, wantLookups: 1},
				{name: "listed by IMDb only", inLibrary: true, noTMDB: true, listed: true, request: true, wantError: true, wantLookups: 1},
			} {
				t.Run(tc.name, func(t *testing.T) {
					id := base + i + 1
					item := "movie:absent-" + strconv.Itoa(id)
					if tc.inLibrary {
						tmdb := strconv.Itoa(id)
						if tc.noTMDB {
							tmdb = ""
						}
						item = seed("title"+strconv.Itoa(i), tmdb, "tt"+strconv.Itoa(id))
					}
					if tc.listed {
						if _, err := store.AddToWatchlist(ctx, "viewer", item); err != nil {
							t.Fatal(err)
						}
					}
					if tc.request {
						if _, err := repo.CreateRequest(ctx, requests.CreateRequestRecord{ID: item, Requester: requests.Viewer{UserID: user, ProfileID: "viewer"}, Input: requests.CreateRequestInput{MediaType: requests.MediaTypeMovie, TMDBID: id, Source: requests.SourceWatchlist, Title: "Movie"}}); err != nil {
							t.Fatal(err)
						}
					}
					reqs := &failedIDLookup{WatchlistRequestService: service}
					reg := Registry{deps: Dependencies{PersonalLists: h, WatchlistTitles: h, WatchlistRequests: reqs}}
					_, err := reg.deleteWatchlistTitle(ctx, &WatchlistTitleInput{MediaType: "movie", TMDBID: id})
					if tc.wantError {
						if problem, ok := errors.AsType[*Problem](err); !ok || problem.Status != TypeDependencyUnavailable.Status {
							t.Errorf("delete = %v, want a dependency error", err)
						}
					} else if err != nil {
						t.Errorf("delete = %v", err)
					}
					if reqs.lookups != tc.wantLookups {
						t.Errorf("TMDB lookups = %d, want %d", reqs.lookups, tc.wantLookups)
					}
					// Only the entry the delete could not match stays.
					if on, err := store.InWatchlist(ctx, "viewer", item); err != nil || on != tc.wantError {
						t.Errorf("item listed = %v, err = %v", on, err)
					}
					if tc.request {
						if req, err := repo.GetRequest(ctx, item); err != nil || req.Outcome != requests.OutcomeCancelled {
							t.Errorf("request not canceled: %+v, %v", req, err)
						}
					}
				})
			}
			t.Run("series with a different TMDB ID", func(t *testing.T) {
				item := "series:tvdb-" + suffix
				mustExec(t, pool, `INSERT INTO media_items(content_id,type,title,tmdb_id,tvdb_id) VALUES($1,'series','Series',$2,$3)`, item, strconv.Itoa(base+6), strconv.Itoa(base+7))
				t.Cleanup(func() { mustExec(t, pool, `DELETE FROM media_items WHERE content_id=$1`, item) })
				mustExec(t, pool, `INSERT INTO media_item_libraries(content_id,media_folder_id) VALUES($1,$2)`, item, folder)
				if _, err := store.AddToWatchlist(ctx, "viewer", item); err != nil {
					t.Fatal(err)
				}
				reg := Registry{deps: Dependencies{PersonalLists: h, WatchlistTitles: h, WatchlistRequests: &failedIDLookup{WatchlistRequestService: service}}}
				_, err := reg.deleteWatchlistTitle(ctx, &WatchlistTitleInput{MediaType: "series", TMDBID: base + 8})
				if problem, ok := errors.AsType[*Problem](err); !ok || problem.Status != TypeDependencyUnavailable.Status {
					t.Errorf("delete = %v, want a dependency error until TVDB identity can be checked", err)
				}
			})
		})
	}
}
