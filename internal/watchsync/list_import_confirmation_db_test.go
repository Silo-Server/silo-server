package watchsync

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Silo-Server/silo-server/internal/historyimport"
)

func TestListImportConfirmationDB(t *testing.T) {
	for _, kind := range []ListKind{ListKindFavorites, ListKindWatchlist} {
		t.Run(string(kind), func(t *testing.T) {
			t.Run("re-add while fetching", func(t *testing.T) { testListingAcknowledgesReaddDB(t, kind, "fetch") })
			t.Run("re-add before acknowledgment", func(t *testing.T) { testListingAcknowledgesReaddDB(t, kind, "acknowledgment") })
			t.Run("listing after re-add", func(t *testing.T) { testListingAcknowledgesReaddDB(t, kind, "before import") })
			t.Run("export with removals disabled", func(t *testing.T) { testExportRestoredMembershipDB(t, kind) })
			t.Run("relist after tombstone", func(t *testing.T) { testListingAfterShadowWriteDB(t, kind, false, false) })
			t.Run("re-add before tombstone write", func(t *testing.T) { testListingAfterShadowWriteDB(t, kind, false, true) })
		})
	}
	t.Run("watchlist/listing after title handoff", func(t *testing.T) {
		testListingAfterShadowWriteDB(t, ListKindWatchlist, true, false)
	})
	t.Run("watchlist/re-add before title handoff write", func(t *testing.T) {
		testListingAfterShadowWriteDB(t, ListKindWatchlist, true, true)
	})
}

type fetchedListHook struct {
	*listAccountStub
	afterFetch func()
}

func (p *fetchedListHook) FetchFavoritesBatch(ctx context.Context, cfg ServerConfig, conn Connection) (FavoriteImportBatch, error) {
	batch, err := p.listAccountStub.FetchFavoritesBatch(ctx, cfg, conn)
	runOnce(&p.afterFetch)
	return batch, err
}

func (p *fetchedListHook) FetchWatchlist(ctx context.Context, cfg ServerConfig, conn Connection) ([]RemoteFavorite, error) {
	rows, err := p.listAccountStub.FetchWatchlist(ctx, cfg, conn)
	runOnce(&p.afterFetch)
	return rows, err
}

func testListingAcknowledgesReaddDB(t *testing.T, kind ListKind, readdAt string) {
	h := newPGListRemovalHarness(t)
	ctx := t.Context()
	id := "movie:readd-after-listing-" + uuid.NewString()
	listed := time.Now().UTC().Add(-time.Hour)
	h.seedMovie(t, id, "A re-added movie")
	h.setTMDBID(t, id, "801")
	h.addLocal(t, kind, id, listed)
	account := &fetchedListHook{listAccountStub: &listAccountStub{key: "plugin:4:list", listed: map[string]time.Time{"801": listed}}}
	conn := h.newConnection(t, listConnection(account.key, kind))
	h.seedShadow(t, conn.ID, kind, id, "tmdb:801", listed)
	var readded bool
	readd := func() {
		h.removeLocal(t, kind, id)
		h.addLocal(t, kind, id, time.Now().UTC())
		readded = true
	}
	repo := &hookRepo{PostgresRepository: h.repo}
	switch readdAt {
	case "fetch":
		account.afterFetch = readd
	case "acknowledgment":
		repo.beforeUpsert = readd
	case "before import":
		readd()
	}
	svc := NewService(repo, registryWith(t, account)).
		WithMatcher(byKeyMatcher{byTMDB: map[string]string{"801": id}}).
		WithUserStoreProvider(staticStoreProvider{store: h.store})
	binding, _ := svc.bindingForKind(kind)
	if _, err := svc.importList(ctx, conn, ServerConfig{}, account, binding); err != nil {
		t.Fatal(err)
	}
	if !readded {
		t.Fatal("the test did not re-add the item")
	}
	protect := readdAt != "before import"
	if state := h.shadowState(t, conn.ID, kind, id); !state.LocalPresent || !state.RemotePresent || (state.LastRemovedLocalAt != nil) != protect {
		t.Errorf("listing left re-add protection %t, want %t: %+v", state.LastRemovedLocalAt != nil, protect, state)
	}
	delete(account.listed, "801")
	if _, err := svc.importList(ctx, conn, ServerConfig{}, account, binding); err != nil {
		t.Fatal(err)
	}
	if got := h.isLocal(t, kind, id); got != protect {
		t.Errorf("local membership after provider omitted the item = %t, want %t", got, protect)
	}
}

func testExportRestoredMembershipDB(t *testing.T, kind ListKind) {
	h := newPGListRemovalHarness(t)
	ctx := t.Context()
	id := "movie:restored-for-export-" + uuid.NewString()
	at := time.Now().UTC().Add(-time.Hour)
	h.seedMovie(t, id, "A restored movie")
	h.setTMDBID(t, id, "801")
	a := &listAccountStub{key: "plugin:1:a", listed: make(map[string]time.Time)}
	b := &listAccountStub{key: "plugin:2:b", listed: map[string]time.Time{"801": at}}
	ca := h.newConnection(t, Connection{Provider: a.key, ExportFavoritesEnabled: true, ExportWatchlistEnabled: true})
	cb := h.newConnection(t, Connection{Provider: b.key, ImportFavoritesEnabled: true, ImportWatchlistEnabled: true})
	if err := h.repo.UpsertListItemStates(ctx, []ListItemState{{
		ConnectionID: ca.ID, ListKind: kind, MediaItemID: id,
		ProviderItemKey: "tmdb:801", Kind: historyimport.KindMovie, LastRemovedLocalAt: &at,
	}}); err != nil {
		t.Fatal(err)
	}
	reg := registryWith(t, a)
	if err := reg.Register(b); err != nil {
		t.Fatal(err)
	}
	svc := NewService(h.repo, reg).
		WithMatcher(byKeyMatcher{byTMDB: map[string]string{"801": id}}).
		WithUserStoreProvider(staticStoreProvider{store: h.store})
	binding, _ := svc.bindingForKind(kind)
	if _, err := svc.importList(ctx, cb, ServerConfig{}, b, binding); err != nil {
		t.Fatal(err)
	}
	if !h.isLocal(t, kind, id) {
		t.Fatal("the import-only connection did not restore membership")
	}
	if _, err := svc.exportList(ctx, ca, ServerConfig{}, a, binding); err != nil {
		t.Fatal(err)
	}
	if _, got := a.listed["801"]; !got {
		t.Error("export-only connection skipped restored membership with removals disabled")
	}
}
