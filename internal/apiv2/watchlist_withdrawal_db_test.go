package apiv2

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/auth"
	mediacatalog "github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/requests"
	"github.com/Silo-Server/silo-server/internal/userdb"
	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
	"github.com/Silo-Server/silo-server/internal/watchlist"
)

type readdAfterRemoval struct {
	*handlers.PersonalDataHandler
	onAbsent func()
	// afterObserve runs once a title delete has read the entry it removes.
	afterObserve func()
}

func (h *readdAfterRemoval) ObserveWatchlistTitle(ctx context.Context, viewer handlers.PersonalListViewer, title watchlist.TitleIDs) (*watchlist.Observation, bool, error) {
	observed, matched, err := h.PersonalDataHandler.ObserveWatchlistTitle(ctx, viewer, title)
	if replace := h.afterObserve; replace != nil {
		h.afterObserve = nil
		replace()
	}
	return observed, matched, err
}

func (h *readdAfterRemoval) WatchlistMembership(ctx context.Context, viewer handlers.PersonalListViewer, keys []watchlist.TitleKey, ids []string) (map[watchlist.TitleKey]bool, map[string]bool, error) {
	titles, items, err := h.PersonalDataHandler.WatchlistMembership(ctx, viewer, keys, ids)
	if err == nil && len(ids) == 1 && !items[ids[0]] && h.onAbsent != nil {
		add := h.onAbsent
		h.onAbsent = nil
		add()
	}
	return titles, items, err
}

func (h *readdAfterRemoval) WatchlistTitleOff(ctx context.Context, viewer handlers.PersonalListViewer, snap watchlist.Snapshot) (bool, error) {
	off, err := h.PersonalDataHandler.WatchlistTitleOff(ctx, viewer, snap)
	if err == nil && off && h.onAbsent != nil {
		add := h.onAbsent
		h.onAbsent = nil
		add()
	}
	return off, err
}

type enabledWithdrawalRepository struct {
	*requests.Repository
	afterWithdrawal func()
}

func (r *enabledWithdrawalRepository) SetOutcome(ctx context.Context, id string, from requests.StateGuard, outcome requests.Outcome, actor requests.Viewer, message string) (*requests.Request, error) {
	req, err := r.Repository.SetOutcome(ctx, id, from, outcome, actor, message)
	if err == nil && r.afterWithdrawal != nil {
		add := r.afterWithdrawal
		r.afterWithdrawal = nil
		add()
	}
	return req, err
}

func (*enabledWithdrawalRepository) GetSettings(context.Context) (requests.Settings, error) {
	return requests.Settings{RequestsEnabled: true}, nil
}

func TestLibraryWatchlistWithdrawalDB(t *testing.T) {
	pool := viewerAccessTestPool(t)
	repo := requests.NewRepository(pool, nil)
	for _, backend := range []string{"postgres", "sqlite"} {
		t.Run(backend, func(t *testing.T) {
			suffix := strconv.FormatInt(time.Now().UnixNano(), 10)
			var user int
			if err := pool.QueryRow(t.Context(), `INSERT INTO users (username,email,password_hash,role,permissions) VALUES ($1::text, $1::text || '@example.test','h','user','{}') RETURNING id`, "withdraw-"+suffix).Scan(&user); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { mustExec(t, pool, `DELETE FROM users WHERE id=$1`, user) })
			ctx := apimw.SetProfileID(apimw.SetClaims(t.Context(), &auth.Claims{UserID: user}), "viewer")
			stores, store := withdrawalStores(t, pgstore.NewPostgresProvider(pool), user, backend)
			items := mediacatalog.NewItemRepository(pool)
			h := &readdAfterRemoval{PersonalDataHandler: handlers.NewPersonalDataHandler(stores, items)}
			h.SetWatchlistTitles(watchlist.NewTitles(pool, items, stores, nil, nil))
			withHook := &enabledWithdrawalRepository{Repository: repo}
			reg := Registry{deps: Dependencies{PersonalLists: h.PersonalDataHandler, WatchlistTitles: h, WatchlistRequests: requests.NewService(withHook, nil, nil)}}
			folder := seedLibrary(t, pool, "withdraw-"+suffix)
			viewer := requests.Viewer{UserID: user, ProfileID: "viewer"}
			for i, scenario := range []string{"imdb", "follow", "readd", "card-readd", "replace-before-delete", "reorder", "same-import-time", "conflict", "card-reorder", "card-replace-before-withdrawal", "card-former-id", "card-current-id", "disabled-imdb", "separate-title", "card-shared-title"} {
				t.Run(scenario, func(t *testing.T) {
					item := "movie:" + suffix + scenario
					id := 760000000 + user*20 + i
					imdb := fmt.Sprintf("tt%d", id)
					tmdb := strconv.Itoa(id)
					if scenario == "conflict" {
						tmdb = strconv.Itoa(id + 1)
					}
					if scenario == "imdb" || scenario == "disabled-imdb" {
						tmdb = ""
					}
					deleteID, former := id, 0
					switch scenario {
					case "card-shared-title":
						tmdb = strconv.Itoa(id + 1000000)
						imdb = ""
						if err := store.CreateProfile(ctx, userstore.Profile{ID: "other", Name: "Other"}); err != nil {
							t.Fatal(err)
						}
						titles := watchlist.NewTitles(pool, items, stores, nil, nil)
						other := watchlist.Viewer{UserID: user, ProfileID: "other"}
						entry, _, err := titles.AddSnapshot(ctx, other, watchlist.Snapshot{MediaType: "movie", TMDBID: id, Title: "Movie"}, time.Now())
						if err != nil {
							t.Fatal(err)
						}
						mustExec(t, pool, `INSERT INTO watchlist_title_aliases(title_id,media_type,provider,provider_id) VALUES($1,'movie','tmdb',$2)`, entry.Title.ID, tmdb)
					case "card-former-id":
						former = id + 1000000
						deleteID = former
					case "card-current-id":
						former = id
						deleteID = id + 1000000
						tmdb = strconv.Itoa(deleteID)
					}
					mustExec(t, pool, `INSERT INTO media_items(content_id,type,title,tmdb_id,imdb_id) VALUES($1,'movie','Movie',$2,$3)`, item, tmdb, imdb)
					t.Cleanup(func() { mustExec(t, pool, `DELETE FROM media_items WHERE content_id=$1`, item) })
					mustExec(t, pool, `INSERT INTO media_item_libraries(content_id,media_folder_id) VALUES($1,$2)`, item, folder)
					if former != 0 {
						mustExec(t, pool, `INSERT INTO stale_media_ids (content_id,provider,provider_id) VALUES ($1,'tmdb',$2)`, item, strconv.Itoa(former))
					}
					addedAt := time.Now().UTC().Add(-time.Hour)
					add := func() {
						if _, err := store.AddToWatchlistAt(ctx, "viewer", item, addedAt); err != nil {
							t.Fatal(err)
						}
					}
					add()
					owner := viewer
					if scenario == "follow" {
						owner.ProfileID = "another"
					}
					create := func(key string) {
						_, err := repo.CreateRequest(ctx, requests.CreateRequestRecord{ID: key, Requester: owner, Input: requests.CreateRequestInput{MediaType: requests.MediaTypeMovie, TMDBID: id, IMDbID: imdb, Source: requests.SourceWatchlist, Title: "Movie"}})
						if err != nil {
							t.Fatal(err)
						}
					}
					create(item)
					if scenario == "follow" {
						if err := repo.FollowTitle(ctx, requests.FollowTarget{MediaType: requests.MediaTypeMovie, TMDBID: id}, viewer); err != nil {
							t.Fatal(err)
						}
					}
					readded := scenario == "readd" || scenario == "card-readd"
					if readded {
						// The second membership read observed the committed deletion.
						// Finish a new add before returning that absence to the caller.
						h.onAbsent = func() { add(); create(item + "-new") }
					}
					if scenario == "card-replace-before-withdrawal" {
						// Another delete finishes and the title is added again
						// between this delete's read and its first withdrawal.
						readded = true
						h.afterObserve = func() {
							finishOtherDelete(t, repo, store, viewer, item)
							addedAt = addedAt.Add(time.Millisecond)
							add()
							create(item + "-new")
						}
					}
					if scenario == "reorder" || scenario == "card-reorder" {
						withHook.afterWithdrawal = func() {
							if err := store.ReplaceWatchlistOrder(ctx, "viewer", []string{item}); err != nil {
								t.Fatal(err)
							}
						}
					}
					if scenario == "replace-before-delete" || scenario == "same-import-time" {
						readded = true
						withHook.afterWithdrawal = func() {
							if _, err := store.RemoveFromWatchlist(ctx, "viewer", item); err != nil {
								t.Fatal(err)
							}
							if scenario == "replace-before-delete" {
								addedAt = addedAt.Add(time.Millisecond)
							}
							add()
							create(item + "-new")
						}
					}
					if scenario == "disabled-imdb" {
						mustExec(t, pool, `UPDATE media_folders SET enabled=false WHERE id=$1`, folder)
						t.Cleanup(func() { mustExec(t, pool, `UPDATE media_folders SET enabled=true WHERE id=$1`, folder) })
					}
					if scenario == "separate-title" {
						titles := watchlist.NewTitles(pool, items, stores, nil, nil)
						_, _, err := titles.AddSnapshot(ctx, watchlist.Viewer{UserID: user, ProfileID: "viewer"}, watchlist.Snapshot{MediaType: "movie", TMDBID: id, Title: "Movie"}, addedAt)
						if err != nil {
							t.Fatal(err)
						}
					}
					deleteDuringWithdrawal(t, ctx, &reg, backend, scenario, item, deleteID)
					if on, err := store.InWatchlist(ctx, "viewer", item); err != nil || on != readded {
						t.Fatalf("item listed = %v, err = %v", on, err)
					}
					checkWithdrawal(t, repo, viewer, item, scenario, readded)
				})
			}
		})
	}
}

// finishOtherDelete takes the item off the watchlist and cancels its request,
// as a delete running alongside the tested one would.
func finishOtherDelete(t *testing.T, repo *requests.Repository, store userstore.UserStore, viewer requests.Viewer, item string) {
	t.Helper()
	if _, err := store.RemoveFromWatchlist(t.Context(), viewer.ProfileID, item); err != nil {
		t.Fatal(err)
	}
	pending := requests.StateGuard{Statuses: []requests.Status{requests.StatusPending}, Outcomes: []requests.Outcome{requests.OutcomeActive}}
	if _, err := repo.SetOutcome(t.Context(), item, pending, requests.OutcomeCancelled, viewer, ""); err != nil {
		t.Fatal(err)
	}
}

func deleteDuringWithdrawal(t *testing.T, ctx context.Context, reg *Registry, backend, scenario, item string, id int) {
	t.Helper()
	remove := func() (err error) {
		if strings.HasPrefix(scenario, "card-") {
			_, err = reg.deleteWatchlistTitle(ctx, &WatchlistTitleInput{MediaType: "movie", TMDBID: id})
		} else {
			_, err = reg.deleteWatchlistEntry(ctx, &WatchlistItemInput{ItemID: ID(item)})
		}
		return err
	}
	err := remove()
	if backend == "postgres" && (strings.HasSuffix(scenario, "reorder") || scenario == "same-import-time") {
		if problem, ok := errors.AsType[*Problem](err); !ok || problem.Status != TypeConflict.Status {
			t.Fatalf("ambiguous change returned %v, want conflict", err)
		}
		if scenario == "same-import-time" {
			return
		}
		err = remove()
	}
	if err != nil {
		t.Fatal(err)
	}
}

func checkWithdrawal(t *testing.T, repo *requests.Repository, viewer requests.Viewer, item, scenario string, readded bool) {
	t.Helper()
	ctx := t.Context()
	if scenario == "follow" {
		following, err := repo.FollowedRequests(ctx, []string{item}, viewer)
		if err != nil || !following[item] {
			t.Fatalf("independent follow lost: %v, %v", following, err)
		}
		return
	}
	if scenario == "conflict" || scenario == "separate-title" {
		if req, err := repo.GetRequest(ctx, item); err != nil || req.Outcome != requests.OutcomeActive {
			t.Fatalf("unrelated request canceled: %v", err)
		}
		return
	}
	if req, err := repo.GetRequest(ctx, item); err != nil || req.Outcome != requests.OutcomeCancelled {
		t.Fatalf("original request still open: %v", err)
	}
	if readded {
		if req, err := repo.GetRequest(ctx, item+"-new"); err != nil || req.Outcome != requests.OutcomeActive {
			t.Fatalf("replacement request lost: %v", err)
		}
	}
}

// Follows reference the central profile even with a SQLite watchlist.
func withdrawalStores(t *testing.T, stores userstore.UserStoreProvider, user int, backend string) (userstore.UserStoreProvider, userstore.UserStore) {
	t.Helper()
	create := func() userstore.UserStore {
		store, err := stores.ForUser(t.Context(), user)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.CreateProfile(t.Context(), userstore.Profile{ID: "viewer", Name: "Viewer"}); err != nil {
			t.Fatal(err)
		}
		return store
	}
	store := create()
	if backend == "sqlite" {
		stores = userdb.NewSQLiteProvider(userdb.NewUserDBPool(userdb.PoolConfig{DataDir: t.TempDir()}))
		t.Cleanup(func() { _ = stores.Close() })
		store = create()
	}
	return stores, store
}
