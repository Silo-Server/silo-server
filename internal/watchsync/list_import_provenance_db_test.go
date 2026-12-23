package watchsync

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Silo-Server/silo-server/internal/historyimport"
)

func TestImportedListProvenanceDB(t *testing.T) {
	for _, kind := range []ListKind{ListKindFavorites, ListKindWatchlist} {
		t.Run(string(kind), func(t *testing.T) { testImportKeepsPeerRemovalDB(t, kind) })
	}
	t.Run("remove between imported add and acknowledgment", testRemovalDuringImportAcknowledgmentDB)
	t.Run("relist after a tombstone in the same batch", testImportedRelistAfterTombstoneDB)
	t.Run("title handoff preserves re-add", testTitleHandoffKeepsReaddDB)
}

func testImportedRelistAfterTombstoneDB(t *testing.T) {
	r := newRemovalRace(t, false)
	at := time.Now().UTC().Add(-time.Hour)
	r.seedShadow(t, r.conn.ID, ListKindFavorites, r.id, "tmdb:801", at)
	r.remove(t)
	r.account.incremental = true
	r.account.changes = []RemoteFavorite{
		{ProviderItemKey: "tmdb:801", Kind: historyimport.KindMovie, Removed: true},
		{ProviderItemKey: "tmdb:801", Kind: historyimport.KindMovie, TMDBID: "801", FavoritedAt: at},
	}
	if _, err := r.svc.importList(t.Context(), r.conn, ServerConfig{}, r.account, r.svc.favoritesBinding()); err != nil {
		t.Fatal(err)
	}
	state := r.shadowState(t, r.conn.ID, ListKindFavorites, r.id)
	if !r.isLocal(t, ListKindFavorites, r.id) || !state.LocalPresent || !state.RemotePresent || state.LastRemovedLocalAt != nil {
		t.Errorf("relist left the pending removal in place: %+v", state)
	}
}

func testImportKeepsPeerRemovalDB(t *testing.T, kind ListKind) {
	for _, mode := range []string{"preserve", "retry retained row", "export before retry", "user re-add"} {
		t.Run(mode, func(t *testing.T) {
			h := newPGListRemovalHarness(t)
			ctx := t.Context()
			id := "movie:peer-" + uuid.NewString()
			at := time.Now().UTC().Add(-time.Hour)
			h.seedMovie(t, id, "Peer imports this movie")
			h.setTMDBID(t, id, "701")
			a := &listAccountStub{key: "plugin:1:a", listed: map[string]time.Time{"701": at}}
			b := &listAccountStub{key: "plugin:2:b", listed: map[string]time.Time{"701": at}}
			ca := listConnection(a.key, kind)
			ca.ExportFavoritesEnabled = mode == "export before retry"
			ca.ExportWatchlistEnabled = mode == "export before retry"
			ca = h.newConnection(t, ca)
			cb := h.newConnection(t, Connection{Provider: b.key, ImportFavoritesEnabled: true, ImportWatchlistEnabled: true})
			h.seedShadow(t, cb.ID, kind, id, "tmdb:701", at)
			// Start with a pending removal on A and no local membership.
			// Main can reach the same state through a removal event or a
			// failed provider call, without the store's durable write.
			pending := ListItemState{
				ConnectionID: ca.ID, ListKind: kind, MediaItemID: id,
				ProviderItemKey: "tmdb:701", Kind: historyimport.KindMovie, RemotePresent: true,
				LastRemovedLocalAt: new(at.Add(time.Minute)),
			}
			if err := h.repo.UpsertListItemStates(ctx, []ListItemState{pending}); err != nil {
				t.Fatal(err)
			}
			reg := registryWith(t, a)
			if err := reg.Register(b); err != nil {
				t.Fatal(err)
			}
			svc := NewService(h.repo, reg).
				WithMatcher(byKeyMatcher{byTMDB: map[string]string{"701": id}}).
				WithUserStoreProvider(staticStoreProvider{store: h.store})
			binding, ok := svc.bindingForKind(kind)
			if !ok {
				t.Fatal("missing list binding")
			}
			if _, err := svc.importList(ctx, cb, ServerConfig{}, b, binding); err != nil {
				t.Fatal(err)
			}
			if !h.isLocal(t, kind, id) {
				t.Fatal("the import-only provider could not restore local membership")
			}
			if mode == "preserve" {
				if state := h.shadowState(t, ca.ID, kind, id); state.LocalPresent || !state.RemotePresent || state.LastRemovedLocalAt == nil {
					t.Errorf("peer import canceled the pending removal: local=%t remote=%t", state.LocalPresent, state.RemotePresent)
				}
				return
			}
			// Isolate the sender and exporter from any add-side shadow
			// update. Local membership still comes from B's import.
			if err := h.repo.UpsertListItemStates(ctx, []ListItemState{pending}); err != nil {
				t.Fatal(err)
			}
			if mode == "user re-add" {
				h.removeLocal(t, kind, id)
				h.addLocal(t, kind, id, time.Now())
			}
			if mode == "export before retry" {
				if _, err := svc.exportList(ctx, ca, ServerConfig{}, a, binding); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := svc.removePendingListItems(ctx, ca, ServerConfig{}, a, binding); err != nil {
				t.Fatal(err)
			}
			want := mode != "user re-add"
			if got := len(a.removed) > 0; got != want {
				t.Errorf("provider removal after %s = %t, want %t", mode, got, want)
			}
			if !h.isLocal(t, kind, id) || len(b.listed) != 1 {
				t.Error("retry disturbed the import-only provider's membership")
			}
		})
	}
}

func testRemovalDuringImportAcknowledgmentDB(t *testing.T) {
	h := newPGListRemovalHarness(t)
	ctx := t.Context()
	const kind = ListKindFavorites
	id := "movie:interrupted-import-" + uuid.NewString()
	h.seedMovie(t, id, "Interrupted import")
	h.setTMDBID(t, id, "801")
	at := time.Now().UTC().Add(-time.Hour)
	account := &listAccountStub{key: "plugin:4:list", listed: map[string]time.Time{"801": at}}
	conn := h.newConnection(t, listConnection(account.key, kind))
	if err := h.repo.UpsertListItemStates(ctx, []ListItemState{{
		ConnectionID: conn.ID, ListKind: kind, MediaItemID: id,
		ProviderItemKey: "tmdb:801", Kind: historyimport.KindMovie,
	}}); err != nil {
		t.Fatal(err)
	}
	repo := &hookRepo{PostgresRepository: h.repo, beforeUpsert: func() {
		if !h.isLocal(t, kind, id) {
			t.Fatal("the import had not added the favorite before acknowledgment")
		}
		h.removeLocal(t, kind, id)
	}}
	svc := NewService(repo, registryWith(t, account)).
		WithMatcher(byKeyMatcher{byTMDB: map[string]string{"801": id}}).
		WithUserStoreProvider(staticStoreProvider{store: h.store})
	if _, err := svc.importList(ctx, conn, ServerConfig{}, account, svc.favoritesBinding()); err != nil {
		t.Fatal(err)
	}
	if state := h.shadowState(t, conn.ID, kind, id); state.LocalPresent || !state.RemotePresent || state.LastRemovedLocalAt == nil {
		t.Errorf("listing acknowledgment erased the intervening removal: local=%t remote=%t marker=%v", state.LocalPresent, state.RemotePresent, state.LastRemovedLocalAt)
	}
}

type importedTitleHandoff struct {
	WatchlistTitles
	itemID string
}

func (p importedTitleHandoff) WatchlistTitleIDs(context.Context, int, string, []WatchlistTitle) (map[WatchlistTitle][]string, error) {
	return nil, nil
}

func (p importedTitleHandoff) PromotedWatchlistItems(context.Context, int, string, WatchlistTitle, []string) ([]string, error) {
	return []string{p.itemID}, nil
}

func testTitleHandoffKeepsReaddDB(t *testing.T) {
	h := newPGListRemovalHarness(t)
	ctx := t.Context()
	const kind = ListKindWatchlist
	id := "movie:re-added-" + uuid.NewString()
	at := time.Now().UTC().Add(-time.Hour)
	title := WatchlistTitle{Kind: historyimport.KindMovie, TMDBID: 701}
	h.seedMovie(t, id, "A re-added watchlist item")
	h.setTMDBID(t, id, "701")
	h.addLocal(t, kind, id, at)
	account := &listAccountStub{key: "plugin:1:a", listed: map[string]time.Time{}}
	conn := h.newConnection(t, listConnection(account.key, kind))
	h.seedShadow(t, conn.ID, kind, title.listItemID(), "tmdb:701", at)
	if err := h.repo.UpsertListItemStates(ctx, []ListItemState{{
		ConnectionID: conn.ID, ListKind: kind, MediaItemID: id,
		ProviderItemKey: "tmdb:701", Kind: historyimport.KindMovie, LocalPresent: true,
		LastRemovedLocalAt: new(at.Add(time.Minute)),
	}}); err != nil {
		t.Fatal(err)
	}
	svc := NewService(h.repo, registryWith(t, account)).
		WithMatcher(byKeyMatcher{byTMDB: map[string]string{"701": id}}).
		WithUserStoreProvider(staticStoreProvider{store: h.store})
	svc.SetWatchlistTitles(importedTitleHandoff{itemID: id})
	b := svc.watchlistBinding()
	if err := svc.reconcileLocalListTitles(ctx, conn, b, nil); err != nil {
		t.Fatal(err)
	}
	if state := h.shadowState(t, conn.ID, kind, id); state.LastRemovedLocalAt == nil {
		t.Error("title handoff cleared the re-add marker without confirmation")
	}
	if _, err := svc.importList(ctx, conn, ServerConfig{}, account, b); err != nil {
		t.Fatal(err)
	}
	if !h.isLocal(t, kind, id) {
		t.Fatal("an absent provider listing deleted the locally re-added item")
	}
	account.listed["701"] = at.Add(2 * time.Minute)
	if _, err := svc.importList(ctx, conn, ServerConfig{}, account, b); err != nil {
		t.Fatal(err)
	}
	if state := h.shadowState(t, conn.ID, kind, id); state.LastRemovedLocalAt != nil {
		t.Errorf("confirmed provider listing left a removal marker at %v", state.LastRemovedLocalAt)
	}
}
