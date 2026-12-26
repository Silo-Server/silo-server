package watchsync

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/historyimport"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

func TestScheduledListRemovalPagingDB(t *testing.T) {
	t.Run("shared key", func(t *testing.T) { testScheduledRemovalSharedKeyDB(t, false) })
	t.Run("shared key across pages", func(t *testing.T) { testScheduledRemovalSharedKeyDB(t, true) })
	t.Run("skip stale SQLite page and retry a failure", testScheduledRemovalPastStalePageDB)
}

type scheduledRemovalPresenceHook struct {
	userstore.UserStore
	beforeRead func()
}

func (s *scheduledRemovalPresenceHook) ListFavoritesByMediaItemsForSync(ctx context.Context, profileID, connectionID string, ids []string) (map[string]bool, error) {
	runOnce(&s.beforeRead)
	return s.UserStore.ListFavoritesByMediaItemsForSync(ctx, profileID, connectionID, ids)
}

func testScheduledRemovalSharedKeyDB(t *testing.T, sqlite bool) {
	r := newRemovalRace(t, sqlite)
	const kind = ListKindFavorites
	r.removeFavorite(t)
	r.conn.ExportFavoritesEnabled = false
	alias := r.id + "-alias"
	r.seedMovie(t, alias, "Another copy")
	at := time.Now().UTC().Add(-time.Hour)
	r.account.listed["801"] = at
	seedPendingScheduledRemoval(t, r, r.id, "tmdb:801", at)
	if sqlite {
		// The first page has the original item and 99 stale rows. The
		// re-added alias has no SQLite event and is beyond that page.
		seedStaleScheduledRemovals(t, r, 99, at.Add(time.Minute))
	}
	seedPendingScheduledRemoval(t, r, alias, "tmdb:801", at.Add(5*time.Minute))
	store := &scheduledRemovalPresenceHook{
		UserStore: r.list,
		beforeRead: func() {
			addToList(t, r.list, r.profileID, kind, alias)
		},
	}
	r.svc.WithUserStoreProvider(staticStoreProvider{store: store})
	if _, err := r.svc.removePendingListItems(t.Context(), r.conn, ServerConfig{}, r.account, r.svc.favoritesBinding()); err != nil {
		t.Fatal(err)
	}
	if len(r.account.removed) != 0 || len(r.account.listed) != 1 {
		t.Errorf("scheduled removal deleted the entry held by a re-added alias: %v", r.account.removed)
	}
	if state := r.shadowState(t, r.conn.ID, kind, r.id); state.LocalPresent || !state.RemotePresent {
		t.Errorf("held removal lost its pending state: local=%t remote=%t", state.LocalPresent, state.RemotePresent)
	}
	if sqlite {
		if state := r.shadowState(t, r.conn.ID, kind, alias); state.LocalPresent {
			t.Error("fixture unexpectedly recorded the SQLite re-add in the shadow")
		}
	}
}

func testScheduledRemovalPastStalePageDB(t *testing.T) {
	r := newRemovalRace(t, true)
	const kind = ListKindFavorites
	r.removeFavorite(t)
	at := time.Now().UTC().Add(-time.Hour)
	seedStaleScheduledRemovals(t, r, 100, at)
	seedPendingScheduledRemoval(t, r, r.id, "tmdb:801", at)
	// The rows tie on both timestamps. The valid item sorts last by ID.
	if _, err := r.pool.Exec(t.Context(), `UPDATE watch_provider_list_items SET updated_at = $2 WHERE connection_id = $1`, r.conn.ID, at); err != nil {
		t.Fatal(err)
	}
	r.account.listed["801"] = at
	failure := errors.New("provider unavailable")
	r.account.removeErr = failure
	if _, err := r.svc.removePendingListItems(t.Context(), r.conn, ServerConfig{}, r.account, r.svc.favoritesBinding()); !errors.Is(err, failure) {
		t.Errorf("scheduled removal did not reach the provider after 100 stale rows: %v", err)
	}
	if state := r.shadowState(t, r.conn.ID, kind, r.id); state.LocalPresent || !state.RemotePresent || state.LastError != "" {
		t.Errorf("failed removal is no longer retryable: local=%t remote=%t error=%q", state.LocalPresent, state.RemotePresent, state.LastError)
	}
	r.account.removeErr = nil
	if _, err := r.svc.removePendingListItems(t.Context(), r.conn, ServerConfig{}, r.account, r.svc.favoritesBinding()); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(r.account.removed, []string{r.id}) {
		t.Errorf("retry after the stale page removed %v, want only the pending favorite", r.account.removed)
	}
	if state := r.shadowState(t, r.conn.ID, kind, r.id); state.RemotePresent {
		t.Error("confirmed removal stayed pending")
	}
}

func seedStaleScheduledRemovals(t *testing.T, r *removalRace, count int, at time.Time) {
	t.Helper()
	for i := range count {
		id := fmt.Sprintf("movie:page-stale-removal-%03d", i)
		addToList(t, r.list, r.profileID, ListKindFavorites, id)
		seedPendingScheduledRemoval(t, r, id, fmt.Sprintf("tmdb:%d", 1000+i), at)
	}
}

func seedPendingScheduledRemoval(t *testing.T, r *removalRace, id, key string, at time.Time) {
	t.Helper()
	if err := r.repo.UpsertListItemStates(t.Context(), []ListItemState{{
		ConnectionID: r.conn.ID, ListKind: ListKindFavorites, MediaItemID: id,
		ProviderItemKey: key, Kind: historyimport.KindMovie, RemotePresent: true, LastRemovedLocalAt: &at,
	}}); err != nil {
		t.Fatal(err)
	}
}
