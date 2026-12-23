package watchsync

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Silo-Server/silo-server/internal/historyimport"
)

type incrementalWatchlistStub struct {
	*listAccountStub
}

func (p incrementalWatchlistStub) FetchWatchlistBatch(ctx context.Context, cfg ServerConfig, conn Connection) (FavoriteImportBatch, error) {
	return p.FetchFavoritesBatch(ctx, cfg, conn)
}

type importShadowWriteHook struct {
	*PostgresRepository
	beforeWrite func()
}

func (r *importShadowWriteHook) MarkListItemImportedRemoval(ctx context.Context, conn Connection, state ListItemState, at time.Time, removedLocally bool) (string, error) {
	runOnce(&r.beforeWrite)
	return r.PostgresRepository.MarkListItemImportedRemoval(ctx, conn, state, at, removedLocally)
}

func (r *importShadowWriteHook) TryHandOverListTitle(ctx context.Context, conn Connection, state ListItemState) (bool, string, error) {
	runOnce(&r.beforeWrite)
	return r.PostgresRepository.TryHandOverListTitle(ctx, conn, state)
}

func testListingAfterShadowWriteDB(t *testing.T, kind ListKind, handoff, concurrentReadd bool) {
	h := newPGListRemovalHarness(t)
	ctx := t.Context()
	id := "movie:ordered-relist-" + uuid.NewString()
	at := time.Now().UTC().Add(-time.Hour)
	h.seedMovie(t, id, "A re-added movie")
	h.setTMDBID(t, id, "801")
	account := incrementalWatchlistStub{&listAccountStub{key: "plugin:4:list", incremental: true}}
	options := listConnection(account.key, kind)
	options.ExportFavoritesEnabled = false
	options.ExportWatchlistEnabled = false
	conn := h.newConnection(t, options)
	h.addLocal(t, kind, id, at)
	h.seedShadow(t, conn.ID, kind, id, "tmdb:801", at)
	readd := func() {
		h.removeLocal(t, kind, id)
		h.addLocal(t, kind, id, time.Now().UTC())
	}
	readd()
	if state := h.shadowState(t, conn.ID, kind, id); !state.LocalPresent || !state.RemotePresent || state.LastRemovedLocalAt == nil {
		t.Fatal("the local re-add did not write a protective marker")
	}
	repo := &importShadowWriteHook{PostgresRepository: h.repo}
	if concurrentReadd {
		repo.beforeWrite = readd
	}
	svc := NewService(repo, registryWith(t, account)).
		WithMatcher(byKeyMatcher{byTMDB: map[string]string{"801": id}}).
		WithUserStoreProvider(staticStoreProvider{store: h.store})
	removed := RemoteFavorite{ProviderItemKey: "tmdb:801", Kind: historyimport.KindMovie, Removed: true}
	listed := RemoteFavorite{ProviderItemKey: "tmdb:801", Kind: historyimport.KindMovie, TMDBID: "801", FavoritedAt: time.Now().UTC()}
	account.changes = []RemoteFavorite{removed, listed}
	if handoff {
		title := WatchlistTitle{Kind: historyimport.KindMovie, TMDBID: 801}
		h.seedShadow(t, conn.ID, kind, title.listItemID(), "tmdb:801", at)
		svc.SetWatchlistTitles(importedTitleHandoff{itemID: id})
		account.changes = []RemoteFavorite{listed}
	}
	binding, _ := svc.bindingForKind(kind)
	if _, err := svc.importList(ctx, conn, ServerConfig{}, account, binding); err != nil {
		t.Fatal(err)
	}
	if repo.beforeWrite != nil {
		t.Fatal("the test did not write the concurrent re-add")
	}
	state := h.shadowState(t, conn.ID, kind, id)
	if !state.LocalPresent || !state.RemotePresent || !h.isLocal(t, kind, id) {
		t.Fatal("the listing did not confirm membership on both sides")
	}
	if protected := state.LastRemovedLocalAt != nil; protected != concurrentReadd {
		t.Errorf("listing left re-add protection %t, want %t", protected, concurrentReadd)
	}
	account.changes = []RemoteFavorite{removed}
	if _, err := svc.importList(ctx, conn, ServerConfig{}, account, binding); err != nil {
		t.Fatal(err)
	}
	if present := h.isLocal(t, kind, id); present != concurrentReadd {
		t.Errorf("local membership after later provider removal = %t, want %t", present, concurrentReadd)
	}
}
