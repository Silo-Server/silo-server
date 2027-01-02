package watchsync

import (
	"context"
	"fmt"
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

func TestOverlappingListOperationsDB(t *testing.T) {
	for _, change := range []ListChange{ListChangeAdded, ListChangeRemoved} {
		for _, fromEvent := range []bool{false, true} {
			for _, applied := range []bool{false, true} {
				name := fmt.Sprintf("%s event=%t applied_before_local_change=%t", change, fromEvent, applied)
				t.Run(name, func(t *testing.T) { testOverlappingListOperationsDB(t, change, fromEvent, applied) })
			}
		}
	}
}

// A provider can apply the first item before or after the opposite local
// change. The newer call must wait for the first call's partial result either way.
func testOverlappingListOperationsDB(t *testing.T, change ListChange, fromEvent, appliedBeforeLocalChange bool) {
	r := newRemovalRace(t, false)
	items := r.cancellationBatch(t)
	newChange := ListChangeRemoved
	if change == ListChangeRemoved {
		newChange = ListChangeAdded
		at := time.Now().UTC().Add(-time.Hour)
		for _, item := range items {
			r.account.listed[item.TMDBID] = at
			r.seedShadow(t, r.conn.ID, ListKindFavorites, item.MediaItemID, item.ProviderItemKey, at)
			r.removeLocal(t, ListKindFavorites, item.MediaItemID)
		}
	}

	ctx, stop := context.WithTimeout(t.Context(), 15*time.Second)
	defer stop()
	firstCtx, cancelFirst := context.WithCancel(ctx)
	defer cancelFirst()
	hold, resume := context.WithCancel(ctx)
	defer resume()
	paused := make(chan struct{})
	pauseAt := items[0].MediaItemID
	if appliedBeforeLocalChange {
		pauseAt = items[1].MediaItemID
	}
	type firstCallKey struct{}
	firstCtx = context.WithValue(firstCtx, firstCallKey{}, true)
	r.account.beforeListItem = func(providerCtx context.Context, item LocalFavorite) error {
		if providerCtx.Value(firstCallKey{}) == nil {
			return nil
		}
		if item.MediaItemID == pauseAt {
			close(paused)
			<-hold.Done()
		}
		if item.MediaItemID == items[1].MediaItemID {
			cancelFirst()
		}
		return providerCtx.Err()
	}
	event := func(change ListChange, items []LocalFavorite) LocalListEvent {
		return LocalListEvent{List: ListKindFavorites, Change: change, UserID: r.userID, ProfileID: r.profileID, Items: items}
	}
	// Separate repositories have independent in-memory lock slots, as on two nodes.
	secondRepo := NewPostgresRepository(r.pool, r.repo.cipher)
	second := NewService(secondRepo, registryWith(t, r.account)).WithUserStoreProvider(staticStoreProvider{store: r.list})
	firstDone := make(chan error, 1)
	go func() {
		if fromEvent {
			firstDone <- r.svc.processLocalListEvent(firstCtx, event(change, items))
			return
		}
		firstDone <- r.svc.SyncConnection(firstCtx, r.conn, "scheduled")
	}()
	select {
	case <-paused:
	case err := <-firstDone:
		t.Fatalf("first call finished before reaching the provider pause: %v", err)
	case <-ctx.Done():
		t.Fatal("first call never reached the provider pause")
	}
	if newChange == ListChangeAdded {
		addToList(t, r.list, r.profileID, ListKindFavorites, r.id)
	} else {
		r.remove(t)
	}
	secondDone := make(chan error, 1)
	go func() { secondDone <- second.processLocalListEvent(ctx, event(newChange, items[:1])) }()
	waited, err := r.waitForListOperationDB(ctx, secondDone)
	resume()
	firstErr := <-firstDone
	if fromEvent && firstErr != nil || !fromEvent && firstErr == nil || firstCtx.Err() == nil {
		t.Errorf("first call should have returned a partial result after cancellation: %v", firstErr)
	}
	if err != nil {
		t.Fatal(err)
	}
	if waited {
		if err := <-secondDone; err != nil {
			t.Fatal(err)
		}
	} else {
		t.Error("the second provider call completed before the first could record its confirmations")
	}
	r.account.beforeListItem = nil

	wantPresent := newChange == ListChangeAdded
	if _, present := r.account.listed["801"]; present != wantPresent {
		t.Errorf("provider has item %t after both calls, want %t", present, wantPresent)
	}
	if st := r.shadowState(t, r.conn.ID, ListKindFavorites, items[1].MediaItemID); st.RemotePresent != (change == ListChangeRemoved) {
		t.Errorf("the interrupted second item should still be pending: %+v", st)
	}
	syncWithin(t, r.svc, r.conn)
	if r.isLocal(t, ListKindFavorites, r.id) != wantPresent {
		t.Error("scheduled reconciliation reverted the newer local change")
	}
	if _, present := r.account.listed["801"]; present != wantPresent {
		t.Errorf("provider has item %t after reconciliation, want %t", present, wantPresent)
	}
}

// Wait for either observable outcome, so the same test exercises the race at
// the old head without waiting for the context deadline there.
func (r *removalRace) waitForListOperationDB(ctx context.Context, done <-chan error) (bool, error) {
	poll := time.NewTicker(10 * time.Millisecond)
	defer poll.Stop()
	for {
		select {
		case err := <-done:
			return false, err
		case <-ctx.Done():
			return false, fmt.Errorf("wait for second list operation: %w", ctx.Err())
		case <-poll.C:
			var waiting bool
			err := r.pool.QueryRow(ctx, `SELECT EXISTS (
				SELECT FROM pg_locks WHERE locktype = 'advisory' AND NOT granted
				  AND database = (SELECT oid FROM pg_database WHERE datname = current_database())
				  AND objid::bigint = (hashtext($1)::bigint & 4294967295)
			)`, r.conn.ID+":"+string(ListKindFavorites)).Scan(&waiting)
			if err != nil || waiting {
				return waiting, err
			}
		}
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
