package watchsync

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Silo-Server/silo-server/internal/historyimport"
)

func TestListReviewRegressionsDB(t *testing.T) {
	t.Run("inbound removal interrupted", testInboundListRemovalInterruptedDB)
	t.Run("watchlist title handoff", testListTitleHandoffDuringRemovalDB)
	t.Run("removal timestamps collide", testStaleListSnapshotWithClockSkewDB)
	t.Run("scheduled removal rechecks presence", testScheduledRemovalRechecksPresenceDB)
	t.Run("successful export clears earlier removal", testConfirmedListExportAcknowledgesReaddDB)
}

func testInboundListRemovalInterruptedDB(t *testing.T) {
	for _, kind := range []ListKind{ListKindFavorites, ListKindWatchlist} {
		t.Run(string(kind), func(t *testing.T) {
			h := newPGListRemovalHarness(t)
			ctx := t.Context()
			id := "movie:inbound-" + uuid.NewString()
			at := time.Now().UTC().Add(-time.Hour)
			h.seedMovie(t, id, "Re-added at the provider")
			h.setTMDBID(t, id, "701")
			h.addLocal(t, kind, id, at)
			account := &listAccountStub{key: "plugin:4:list", listed: map[string]time.Time{}}
			conn := h.newConnection(t, listConnection(account.key, kind))
			h.seedShadow(t, conn.ID, kind, id, "tmdb:701", at)

			// Stop immediately after the store commits the imported removal.
			remove := h.store.RemoveSyncedFavorite
			if kind == ListKindWatchlist {
				remove = h.store.RemoveSyncedWatchlistEntry
			}
			if removed, err := remove(ctx, h.profileID, id, conn.ID); err != nil || !removed {
				t.Fatalf("imported local removal = %t, %v", removed, err)
			}
			if state := h.shadowState(t, conn.ID, kind, id); state.RemotePresent || state.LocalPresent || state.LastRemovedRemoteAt == nil {
				t.Error("store commit did not acknowledge the provider removal")
			}
			// The provider lists it again without a trustworthy timestamp.
			account.listed["701"] = time.Time{}
			svc := NewService(h.repo, registryWith(t, account)).
				WithMatcher(byKeyMatcher{byTMDB: map[string]string{"701": id}}).
				WithUserStoreProvider(staticStoreProvider{store: h.store})
			syncWithin(t, svc, conn)
			if !h.isLocal(t, kind, id) || len(account.removed) != 0 {
				t.Errorf("the next sync rejected the provider re-add: removals=%v", account.removed)
			}
		})
	}
}

type racingWatchlistHandoff struct {
	WatchlistTitles
	itemID      string
	afterLookup func()
}

func (r racingWatchlistHandoff) WatchlistTitleIDs(context.Context, int, string, []WatchlistTitle) (map[WatchlistTitle][]string, error) {
	return nil, nil
}

func (r racingWatchlistHandoff) PromotedWatchlistItems(context.Context, int, string, WatchlistTitle, []string) ([]string, error) {
	r.afterLookup()
	return []string{r.itemID}, nil
}

func testListTitleHandoffDuringRemovalDB(t *testing.T) {
	for _, scenario := range []string{"promotion", "readd"} {
		t.Run(scenario, func(t *testing.T) {
			h := newPGListRemovalHarness(t)
			ctx := t.Context()
			id := "movie:promotion-" + uuid.NewString()
			const kind = ListKindWatchlist
			titleID := (WatchlistTitle{Kind: historyimport.KindMovie, TMDBID: 711}).listItemID()
			at := time.Now().UTC().Add(-time.Hour)
			h.seedMovie(t, id, "Promoted")
			h.setTMDBID(t, id, "711")
			h.addLocal(t, kind, id, at)
			account := &listAccountStub{key: "plugin:4:list", listed: map[string]time.Time{"711": at}}
			conn := h.newConnection(t, listConnection(account.key, kind))
			h.seedShadow(t, conn.ID, kind, titleID, "tmdb:711", at)
			h.seedPendingExport(t, conn, kind, id)
			if scenario == "readd" {
				if err := h.repo.MarkListItemLocalRemoved(ctx, conn, kind, titleID, at); err != nil {
					t.Fatal(err)
				}
			}
			svc := NewService(h.repo, registryWith(t, account)).
				WithMatcher(byKeyMatcher{byTMDB: map[string]string{"711": id}}).
				WithUserStoreProvider(staticStoreProvider{store: h.store})
			svc.SetWatchlistTitles(racingWatchlistHandoff{itemID: id, afterLookup: func() {
				h.removeLocal(t, kind, id)
			}})
			if _, err := svc.importList(ctx, conn, ServerConfig{}, account, svc.watchlistBinding()); err != nil &&
				!strings.Contains(err.Error(), "watchlist item removed during title handoff") {
				t.Fatal(err)
			}
			if h.isLocal(t, kind, id) {
				t.Error("the rest of the import restored the removed library item")
			}
			if item := h.shadowState(t, conn.ID, kind, id); item.LocalPresent || item.LastRemovedLocalAt == nil {
				t.Error("title handoff cleared the library item's removal")
			}
			if title := h.shadowState(t, conn.ID, kind, titleID); !title.RemotePresent {
				t.Error("title handoff retired the source after an intervening removal")
			}
		})
	}
}

func testStaleListSnapshotWithClockSkewDB(t *testing.T) {
	r := newRemovalRace(t, false)
	ctx := t.Context()
	const kind = ListKindFavorites
	at := time.Now().UTC().Add(-time.Hour)
	r.seedShadow(t, r.conn.ID, kind, r.id, "tmdb:801", at)
	if err := r.repo.MarkListItemExported(ctx, r.conn, kind, r.id, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	r.remove(t)
	first := r.shadowState(t, r.conn.ID, kind, r.id).LastRemovedLocalAt
	b := r.svc.favoritesBinding()
	removed, err := r.svc.removedListItems(ctx, r.conn, b)
	if err != nil {
		t.Fatal(err)
	}
	addToList(t, r.list, r.profileID, kind, r.id)
	r.remove(t)
	second := r.shadowState(t, r.conn.ID, kind, r.id).LastRemovedLocalAt
	if first == nil || second == nil || !first.Equal(*second) {
		t.Fatal("fixture did not produce two equal clamped removal times")
	}
	if err := r.svc.recordListedItems(ctx, []ListItemState{{
		ConnectionID: r.conn.ID, ListKind: kind, MediaItemID: r.id, LocalPresent: true,
	}}, removed); err != nil {
		t.Fatal(err)
	}
	if state := r.shadowState(t, r.conn.ID, kind, r.id); state.LocalPresent || state.LastRemovedLocalAt == nil {
		t.Error("the stale listing cleared the second removal")
	}
}

type scheduledRemovalReadHook struct {
	*PostgresRepository
	afterRead func()
}

func (r *scheduledRemovalReadHook) ListPendingListItemRemovals(ctx context.Context, id string, kind ListKind, after *ListItemState, limit int) ([]ListItemState, error) {
	states, err := r.PostgresRepository.ListPendingListItemRemovals(ctx, id, kind, after, limit)
	if err == nil && len(states) > 0 {
		runOnce(&r.afterRead)
	}
	return states, err
}

func testScheduledRemovalRechecksPresenceDB(t *testing.T) {
	r := newRemovalRace(t, false)
	const kind = ListKindFavorites
	at := time.Now().UTC().Add(-time.Hour)
	r.account.listed["801"] = at
	r.seedShadow(t, r.conn.ID, kind, r.id, "tmdb:801", at)
	r.remove(t)
	hook := &scheduledRemovalReadHook{PostgresRepository: r.pgListRemovalHarness.repo, afterRead: func() {
		addToList(t, r.list, r.profileID, kind, r.id)
	}}
	svc := NewService(hook, registryWith(t, r.account)).
		WithUserStoreProvider(staticStoreProvider{store: r.list})
	r.conn.ExportFavoritesEnabled = false
	if _, err := svc.removePendingListItems(t.Context(), r.conn, ServerConfig{}, r.account, svc.favoritesBinding()); err != nil {
		t.Fatal(err)
	}
	if len(r.account.removed) != 0 {
		t.Errorf("scheduled sync sent a stale removal: %v", r.account.removed)
	}
}

func testConfirmedListExportAcknowledgesReaddDB(t *testing.T) {
	r := newRemovalRace(t, false)
	r.account.beforeExport = func([]LocalFavorite) error {
		r.account.beforeExport = nil
		r.remove(t)
		addToList(t, r.list, r.profileID, ListKindFavorites, r.id)
		return nil
	}
	if _, err := r.svc.exportList(t.Context(), r.conn, ServerConfig{}, r.account, r.svc.favoritesBinding()); err != nil {
		t.Fatal(err)
	}
	delete(r.account.listed, "801")
	syncWithin(t, r.svc, r.conn)
	if r.isLocal(t, ListKindFavorites, r.id) || len(r.account.listed) != 0 {
		t.Error("the confirmed re-add masked a later provider removal")
	}
}
