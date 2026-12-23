package watchsync

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Silo-Server/silo-server/internal/historyimport"
)

func testCanceledListExportDB(t *testing.T, fromEvent bool) {
	r := newRemovalRace(t, false)
	items := r.cancellationBatch(t)

	// The first movie leaves Silo after the provider lists it but before
	// cancellation interrupts the second export.
	r.cancelListBatch(t, fromEvent, ListChangeAdded, items, func() { r.remove(t) })
	if _, listed := r.account.listed["801"]; !listed || len(r.account.listed) != 1 {
		t.Fatalf("provider lists %v, want only the accepted movie", r.account.listed)
	}
	if st := r.shadowState(t, r.conn.ID, ListKindFavorites, r.id); st.LocalPresent || !st.RemotePresent || st.LastExportedAt == nil {
		t.Errorf("accepted export shadow = %+v, want local removal and confirmed export", st)
	}
	if st := r.shadowState(t, r.conn.ID, ListKindFavorites, items[1].MediaItemID); !st.LocalPresent || st.RemotePresent || st.LastError != "" {
		t.Errorf("interrupted export shadow = %+v, want it still pending", st)
	}

	syncWithin(t, r.svc, r.conn)
	if r.isLocal(t, ListKindFavorites, r.id) {
		t.Error("the next sync brought back the movie removed during export")
	}
	if _, listed := r.account.listed["802"]; !listed || len(r.account.listed) != 1 {
		t.Errorf("after retry the provider lists %v, want only the second movie", r.account.listed)
	}
}

func testCanceledListRemovalDB(t *testing.T, fromEvent bool) {
	r := newRemovalRace(t, false)
	items := r.cancellationBatch(t)
	at := time.Now().UTC().Add(-time.Hour)
	for _, item := range items {
		r.account.listed[item.TMDBID] = at
		r.seedShadow(t, r.conn.ID, ListKindFavorites, item.MediaItemID, item.ProviderItemKey, at)
		r.removeLocal(t, ListKindFavorites, item.MediaItemID)
	}

	// The first movie is added back in Silo after the provider drops it.
	r.cancelListBatch(t, fromEvent, ListChangeRemoved, items, func() {
		addToList(t, r.list, r.profileID, ListKindFavorites, r.id)
	})
	if _, listed := r.account.listed["802"]; !listed || len(r.account.listed) != 1 {
		t.Fatalf("provider lists %v, want only the movie whose removal was interrupted", r.account.listed)
	}
	if st := r.shadowState(t, r.conn.ID, ListKindFavorites, r.id); !st.LocalPresent || st.RemotePresent || st.LastRemovedRemoteAt == nil {
		t.Errorf("accepted removal shadow = %+v, want local re-add and confirmed provider removal", st)
	}
	if st := r.shadowState(t, r.conn.ID, ListKindFavorites, items[1].MediaItemID); st.LocalPresent || !st.RemotePresent || st.LastError != "" {
		t.Errorf("interrupted removal shadow = %+v, want it still pending", st)
	}

	syncWithin(t, r.svc, r.conn)
	if !r.isLocal(t, ListKindFavorites, r.id) {
		t.Error("the next sync removed the re-added movie")
	}
	if _, listed := r.account.listed["801"]; !listed || len(r.account.listed) != 1 {
		t.Errorf("after retry the provider lists %v, want only the re-added movie", r.account.listed)
	}
}

func (r *removalRace) cancellationBatch(t *testing.T) []LocalFavorite {
	t.Helper()
	other := "movie:other-" + uuid.NewString()
	r.seedMovie(t, other, "Interrupted")
	r.setTMDBID(t, other, "802")
	r.svc.WithMatcher(byKeyMatcher{byTMDB: map[string]string{"801": r.id, "802": other}})
	at := time.Now().UTC()
	r.addLocal(t, ListKindFavorites, other, at.Add(time.Minute))
	return []LocalFavorite{
		{MediaItemID: r.id, ProviderItemKey: "tmdb:801", Kind: historyimport.KindMovie, TMDBID: "801", FavoritedAt: at},
		{MediaItemID: other, ProviderItemKey: "tmdb:802", Kind: historyimport.KindMovie, TMDBID: "802", FavoritedAt: at.Add(time.Minute)},
	}
}

func (r *removalRace) cancelListBatch(t *testing.T, fromEvent bool, change ListChange, items []LocalFavorite, afterAccept func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r.account.beforeListItem = func(providerCtx context.Context, item LocalFavorite) error {
		if item.MediaItemID != items[1].MediaItemID {
			return nil
		}
		afterAccept()
		cancel()
		if err := providerCtx.Err(); err != nil {
			return err
		}
		t.Fatal("the provider call did not receive the cancellation")
		return nil
	}
	defer func() { r.account.beforeListItem = nil }()

	if fromEvent {
		event := LocalListEvent{
			List: ListKindFavorites, Change: change, UserID: r.userID, ProfileID: r.profileID, Items: items,
		}
		if err := r.svc.processLocalListEvent(ctx, event); err != nil {
			t.Errorf("list event did not record the partial result: %v", err)
		}
	} else if err := r.svc.SyncConnection(ctx, r.conn, "scheduled"); err == nil {
		t.Error("sync succeeded despite cancellation")
	}
	if ctx.Err() == nil {
		t.Fatal("the provider never reached the interrupted item")
	}
}
