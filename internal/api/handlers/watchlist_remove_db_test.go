package handlers

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/userdb"
	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
	"github.com/Silo-Server/silo-server/internal/watchlist"
	"github.com/Silo-Server/silo-server/internal/watchsync"
)

type removalEvents struct {
	events     []watchsync.LocalListEvent
	afterFirst func()
}

func (e *removalEvents) HandleLocalListEvent(_ context.Context, event watchsync.LocalListEvent) error {
	e.events = append(e.events, event)
	if len(e.events) == 1 && e.afterFirst != nil {
		e.afterFirst()
	}
	return nil
}

type watchlistRemovalCase struct {
	name                                          string
	title, library, promote, replace, late, readd bool
	partial                                       bool
	wantRemoved, wantExport                       bool
}

func watchlistRemovalCases() []watchlistRemovalCase {
	return []watchlistRemovalCase{
		{name: "late add", late: true},
		{name: "replacement", library: true, replace: true},
		{name: "library only", library: true, wantRemoved: true, wantExport: true},
		{name: "promotion insert before title lock", title: true, partial: true, wantRemoved: true, wantExport: true},
		{name: "replacement during promotion", title: true, partial: true, replace: true},
		{name: "promotion retry", title: true, partial: true, promote: true, wantRemoved: true, wantExport: true},
		{name: "independent add before promotion", title: true, late: true, promote: true},
		{name: "promotion", title: true, promote: true, wantRemoved: true, wantExport: true},
		{name: "replacement after promotion", title: true, promote: true, replace: true},
		{name: "add alongside title", title: true, late: true},
		{name: "readd on removal export", title: true, library: true, readd: true, wantExport: true},
	}
}

func TestWatchlistTitleLibraryRemovalDB(t *testing.T) {
	f := newPagingIntegrationFixture(t)
	config := f.pool.Config()
	config.MaxConns = 1
	pool, err := pgxpool.NewWithConfig(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	sqlite := userdb.NewSQLiteProvider(userdb.NewUserDBPool(userdb.PoolConfig{DataDir: t.TempDir()}))
	t.Cleanup(func() { _ = sqlite.Close() })
	item := f.ids[1]
	id := 740000000 + f.account
	f.exec(t, "UPDATE media_items SET tmdb_id=$2 WHERE content_id=$1", item, strconv.Itoa(id))
	t.Cleanup(func() { _, _ = f.pool.Exec(context.Background(), "DELETE FROM watchlist_titles WHERE tmdb_id=$1", id) })
	for name, provider := range map[string]userstore.UserStoreProvider{"postgres": pgstore.NewPostgresProvider(pool), "sqlite": sqlite} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			store, err := provider.ForUser(ctx, f.account)
			if err != nil {
				t.Fatal(err)
			}
			repo := catalog.NewItemRepository(f.pool)
			titles := watchlist.NewTitles(pool, repo, provider, nil, nil)
			at := time.Now().UTC().Truncate(time.Second)
			for _, tc := range watchlistRemovalCases() {
				t.Run(tc.name, func(t *testing.T) {
					profile := f.ids[0] + name + tc.name
					if err := store.CreateProfile(ctx, userstore.Profile{ID: profile, Name: tc.name}); err != nil {
						t.Fatal(err)
					}
					viewer := PersonalListViewer{UserID: f.account, ProfileID: profile, Access: catalog.AccessFilter{AllowedLibraryIDs: []int{f.library}}}
					var dispatch removalEvents
					h := &PersonalDataHandler{storeProvider: provider, itemRepo: repo, watchlistTitles: titles, localListDispatcher: &dispatch}
					add := func() {
						t.Helper()
						if ok, err := store.AddToWatchlistAt(ctx, profile, item, at); err != nil || !ok {
							t.Fatalf("add = %v, %v", ok, err)
						}
					}
					if tc.library {
						add()
					}
					if tc.readd {
						dispatch.afterFirst = add
					}
					if tc.title {
						if _, _, err := titles.AddSnapshot(ctx, viewer.watchlistViewer(), watchlist.Snapshot{MediaType: "movie", TMDBID: id, Title: "Movie"}, at); err != nil {
							t.Fatal(err)
						}
					}
					observed, _, err := h.ObserveWatchlistTitle(ctx, viewer, watchlist.TitleIDs{TitleKey: watchlist.TitleKey{MediaType: "movie", TMDBID: id}})
					if err != nil {
						t.Fatal(err)
					}
					if tc.partial {
						// A promoter could write through the user store and stop before deleting the source.
						if ok, err := store.AddPromotedWatchlistEntry(ctx, profile, item, at, observed.PromotionSource()); err != nil || !ok {
							t.Fatalf("partial promotion = %v, %v", ok, err)
						}
					}
					if tc.late {
						add()
					}
					if tc.promote {
						want := 1
						if tc.late {
							want = 0
						}
						if moved, err := titles.PromoteProfile(ctx, viewer.watchlistViewer()); err != nil || len(moved) != want {
							t.Fatalf("promotion = %v, %v", moved, err)
						}
					}
					if tc.replace {
						if ok, err := store.RemoveFromWatchlist(ctx, profile, item); err != nil || !ok {
							t.Fatalf("replace = %v, %v", ok, err)
						}
						add()
					}
					err = h.RemoveWatchlistTitle(ctx, viewer, "movie", id, observed)
					// Postgres cannot tell this same-dated replacement from a reorder.
					ambiguous := name == "postgres" && tc.library && tc.replace
					if apiErr, ok := errors.AsType[*APIError](err); ambiguous != (ok && apiErr.Status == http.StatusConflict) || !ambiguous && err != nil {
						t.Fatalf("remove = %v, want conflict %v", err, ambiguous)
					}
					entry, err := store.GetWatchlistEntry(ctx, profile, item)
					if err != nil || (entry == nil) != tc.wantRemoved {
						t.Errorf("entry = %+v, %v, want removed %v", entry, err, tc.wantRemoved)
					}
					dispatch.check(t, tc.wantExport, viewer, item)
				})
			}
		})
	}
}

func (e *removalEvents) check(t *testing.T, want bool, viewer PersonalListViewer, item string) {
	t.Helper()
	events := e.events
	if !want {
		if len(events) != 0 {
			t.Errorf("exported stale removal: %+v", events)
		}
		return
	}
	if len(events) != 1 ||
		events[0].Change != watchsync.ListChangeRemoved || events[0].ProfileID != viewer.ProfileID || events[0].UserID != viewer.UserID ||
		events[0].List != watchsync.ListKindWatchlist || len(events[0].Items) != 1 || events[0].Items[0].MediaItemID != item {
		t.Errorf("removal export = %+v", events)
	}
}
