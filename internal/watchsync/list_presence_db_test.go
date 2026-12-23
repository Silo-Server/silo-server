package watchsync

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Silo-Server/silo-server/internal/historyimport"
	"github.com/Silo-Server/silo-server/internal/userdb"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

func addToList(t *testing.T, store userstore.UserStore, profileID string, kind ListKind, id string) {
	t.Helper()
	add := store.AddFavoriteAt
	if kind == ListKindWatchlist {
		add = store.AddToWatchlistAt
	}
	if added, err := add(t.Context(), profileID, id, time.Now().UTC()); err != nil || !added {
		t.Fatalf("add %s to %s = (%v, %v), want (true, nil)", id, kind, added, err)
	}
}

// The profile's list can live in SQLite, where the PostgreSQL list table has
// no row for an item that is still listed.
func testExportOfListedItemSQLiteDB(t *testing.T, kind ListKind) {
	h, svc, conn, _ := exportOnlySync(t, kind)
	store := userdb.NewSQLiteUserStore(openUserDB(t))
	svc.WithUserStoreProvider(staticStoreProvider{store: store})
	listed, gone := "movie:listed-"+uuid.NewString(), "movie:gone-"+uuid.NewString()
	title := WatchlistTitle{Kind: historyimport.KindMovie, TMDBID: 603}.listItemID()
	h.seedMovie(t, listed, "Listed Without IDs")
	h.seedMovie(t, gone, "Off The List")
	addToList(t, store, h.profileID, kind, listed)
	for _, id := range []string{listed, gone, title} {
		h.seedPendingExport(t, conn, kind, id)
	}

	syncWithin(t, svc, conn)
	h.wantHeldOut(t, conn, kind, listed)
	for _, id := range []string{gone, title} {
		if st := h.shadowState(t, conn.ID, kind, id); st.LocalPresent || st.LastError != "" {
			t.Fatalf("shadow of %s = %+v, want local_present=false without an error", id, st)
		}
	}

	h.setTMDBID(t, listed, "601")
	syncWithin(t, svc, conn)
	h.wantExported(t, conn, kind, listed)
}

// hookRepo runs each hook once, right beside the write it is named for. A test
// changes the list there, between a presence check and that write.
type hookRepo struct {
	*PostgresRepository
	beforeMark, afterMark, beforeUpsert, beforeSettle func()
}

func runOnce(hook *func()) {
	if run := *hook; run != nil {
		*hook = nil
		run()
	}
}

func (r *hookRepo) MarkListItemLocalRemoved(ctx context.Context, conn Connection, kind ListKind, mediaItemID string, at time.Time) error {
	runOnce(&r.beforeMark)
	err := r.PostgresRepository.MarkListItemLocalRemoved(ctx, conn, kind, mediaItemID, at)
	runOnce(&r.afterMark)
	return err
}

func (r *hookRepo) UpsertListItemStates(ctx context.Context, states []ListItemState) error {
	runOnce(&r.beforeUpsert)
	return r.PostgresRepository.UpsertListItemStates(ctx, states)
}

func (r *hookRepo) SettleUnsendableListItemExport(ctx context.Context, connectionID string, kind ListKind, mediaItemID string, listed bool, at time.Time, reason string) error {
	runOnce(&r.beforeSettle)
	return r.PostgresRepository.SettleUnsendableListItemExport(ctx, connectionID, kind, mediaItemID, listed, at, reason)
}

// testReaddDuringRemovalEventDB re-adds an item after its removal event found
// it off the list. The provider keeps the item, and the row says it is listed,
// so no later run sends the removal either.
func testReaddDuringRemovalEventDB(t *testing.T, sqlite, uncommitted bool) {
	h := newPGListRemovalHarness(t)
	kind := ListKindFavorites
	id := "movie:late-" + uuid.NewString()
	h.seedMovie(t, id, "Late Re-add")
	at := time.Now().UTC().Add(-time.Hour)
	account := &listAccountStub{key: "plugin:4:list", listed: map[string]time.Time{"801": at}}
	conn := h.newConnection(t, listConnection(account.key, kind))
	h.seedShadow(t, conn.ID, kind, id, "tmdb:801", at)

	var store userstore.UserStore = h.store
	if sqlite {
		store = userdb.NewSQLiteUserStore(openUserDB(t))
	}
	repo := &hookRepo{PostgresRepository: h.repo}
	if uncommitted {
		repo.beforeMark = func() { h.readdCommittingUnderMark(t, id) }
	} else {
		repo.afterMark = func() { addToList(t, store, h.profileID, kind, id) }
	}
	svc := NewService(repo, registryWith(t, account)).
		WithMatcher(byKeyMatcher{byTMDB: map[string]string{"801": id}}).
		WithUserStoreProvider(staticStoreProvider{store: store})

	if err := svc.processLocalListEvent(t.Context(), LocalListEvent{
		List: kind, Change: ListChangeRemoved, UserID: h.userID, ProfileID: h.profileID,
		Items: []LocalFavorite{{MediaItemID: id, Kind: historyimport.KindMovie, TMDBID: "801"}},
	}); err != nil {
		t.Fatal(err)
	}
	if len(account.removed) != 0 {
		t.Errorf("provider removals = %v, want none after the re-add", account.removed)
	}
	h.wantExported(t, conn, kind, id)

	// Only removals run, so neither an import nor an export repairs the row
	// first. A sync reads its flags from the stored connection.
	off := false
	conn, err := h.repo.UpdateConnectionSettings(t.Context(), conn.Provider, h.userID, h.profileID, nil,
		ConnectionUpdate{ImportFavoritesEnabled: &off, ExportFavoritesEnabled: &off}, nil)
	if err != nil {
		t.Fatal(err)
	}
	syncWithin(t, svc, conn)
	if len(account.removed) != 0 {
		t.Errorf("provider removals after a later sync = %v, want none", account.removed)
	}
}

// readdCommittingUnderMark leaves a re-add open in a transaction and commits
// it once the removal mark waits for its row lock. The mark then can't see the
// list row the re-add wrote.
func (h *pgListRemovalHarness) readdCommittingUnderMark(t *testing.T, id string) {
	t.Helper()
	ctx := t.Context()
	tx, err := h.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO user_favorites (user_id, profile_id, media_item_id, added_at) VALUES ($1, $2, $3, now())`,
		h.userID, h.profileID, id); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `UPDATE watch_provider_list_items SET local_present = true, last_error = '' WHERE media_item_id = $1`, id); err != nil {
		t.Fatal(err)
	}
	var pid int32
	if err := tx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	t.Cleanup(func() { <-done })
	go func() {
		defer close(done)
		waiting := false
		for deadline := time.Now().Add(10 * time.Second); !waiting && time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) { //nolint:forbidigo // polls pg_stat_activity, the observable state a blocked mark changes
			if err := h.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid)))`, pid).Scan(&waiting); err != nil {
				t.Errorf("watch for the blocked mark: %v", err)
				break
			}
		}
		if !waiting {
			t.Error("the removal mark never waited for the open re-add")
		}
		if err := tx.Commit(ctx); err != nil {
			t.Errorf("commit the re-add: %v", err)
		}
	}()
}

// removalRace is one listed movie on a connection with every favorites flow
// on, whose list lives in PostgreSQL or SQLite.
type removalRace struct {
	*pgListRemovalHarness
	id      string
	list    userstore.UserStore
	sqlite  bool
	repo    *hookRepo
	svc     *Service
	conn    Connection
	account *listAccountStub
}

func newRemovalRace(t *testing.T, sqlite bool) *removalRace {
	t.Helper()
	h := newPGListRemovalHarness(t)
	r := &removalRace{pgListRemovalHarness: h, id: "movie:race-" + uuid.NewString(), list: h.store, sqlite: sqlite}
	r.repo = &hookRepo{PostgresRepository: h.repo}
	r.account = &listAccountStub{key: "plugin:4:list", listed: map[string]time.Time{}}
	h.seedMovie(t, r.id, "Removed Again")
	h.setTMDBID(t, r.id, "801")
	if sqlite {
		r.list = userdb.NewSQLiteUserStore(openUserDB(t))
	}
	addToList(t, r.list, h.profileID, ListKindFavorites, r.id)
	r.conn = h.newConnection(t, listConnection(r.account.key, ListKindFavorites))
	r.svc = NewService(r.repo, registryWith(t, r.account)).
		WithMatcher(byKeyMatcher{byTMDB: map[string]string{"801": r.id}}).
		WithUserStoreProvider(staticStoreProvider{store: r.list})
	return r
}

func (r *removalRace) event(t *testing.T, change ListChange) {
	t.Helper()
	if err := r.svc.processLocalListEvent(t.Context(), LocalListEvent{
		List: ListKindFavorites, Change: change, UserID: r.userID, ProfileID: r.profileID,
		Items: []LocalFavorite{{MediaItemID: r.id, Kind: historyimport.KindMovie, TMDBID: "801", FavoritedAt: time.Now().UTC()}},
	}); err != nil {
		t.Fatal(err)
	}
}

// remove takes the movie off the list. PostgreSQL records that in the same
// write; with SQLite only the removal event does.
func (r *removalRace) remove(t *testing.T) {
	t.Helper()
	r.removeFavorite(t)
	if r.sqlite {
		r.event(t, ListChangeRemoved)
	}
}

func (r *removalRace) removeFavorite(t *testing.T) {
	t.Helper()
	if removed, err := r.list.RemoveFavorite(t.Context(), r.profileID, r.id); err != nil || !removed {
		t.Fatalf("RemoveFavorite = (%v, %v), want (true, nil)", removed, err)
	}
}

// An event can record its SQLite removal during an export. Its provider call
// waits for the in-flight export, which these synchronous hooks cannot do.
func (r *removalRace) removeDuringExport(t *testing.T) {
	t.Helper()
	r.removeFavorite(t)
	if r.sqlite {
		items := []LocalFavorite{{MediaItemID: r.id, Kind: historyimport.KindMovie, TMDBID: "801"}}
		if _, err := r.svc.markAbsentListItems(t.Context(), r.conn, r.svc.favoritesBinding(), items, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
}

// wantGone checks after two syncs that the movie is on neither list.
func (r *removalRace) wantGone(t *testing.T) {
	t.Helper()
	for range 2 {
		syncWithin(t, r.svc, r.conn)
	}
	if listed, err := r.list.IsFavorite(t.Context(), r.profileID, r.id); err != nil || listed {
		t.Errorf("IsFavorite = (%v, %v), want (false, nil)", listed, err)
	}
	if len(r.account.listed) != 0 {
		t.Errorf("provider still lists %v", r.account.listed)
	}
}

// The provider rejects removals until the export is over, so the next import
// still finds the listing the export made.
func testRemovalDuringExportDB(t *testing.T, sqlite, fromEvent bool) {
	r := newRemovalRace(t, sqlite)
	r.account.beforeExport = func(items []LocalFavorite) error {
		r.account.beforeExport = nil
		r.removeDuringExport(t)
		// The provider dates the listing when it receives it. PostgreSQL keeps
		// microseconds, so a finer time could pass the export's own.
		items[0].FavoritedAt = time.Now().UTC().Truncate(time.Microsecond)
		return nil
	}
	r.account.removeErr = errors.New("provider unavailable")
	if fromEvent {
		r.event(t, ListChangeAdded)
	} else if err := r.svc.SyncConnection(t.Context(), r.conn, "scheduled"); err == nil {
		t.Error("sync succeeded, want the failed provider removal")
	}
	r.account.removeErr = nil
	if len(r.account.listed) != 1 {
		t.Fatalf("provider lists %v, want the exported movie", r.account.listed)
	}
	if r.account.beforeExport != nil {
		t.Fatal("nothing was exported; the case needs a removal during an export")
	}
	if st := r.shadowState(t, r.conn.ID, ListKindFavorites, r.id); st.LocalPresent {
		t.Errorf("shadow = %+v, want local_present=false", st)
	}
	r.wantGone(t)
}

// The movie leaves the list before the added event runs, or between the list
// read and the upsert that marks it listed. The sync has no row for it yet, so
// the removal has nowhere to be recorded.
func testRemovalBeforeExportDB(t *testing.T, sqlite, fromEvent, beforeUpsert bool) {
	r := newRemovalRace(t, sqlite)
	if fromEvent {
		r.seedPendingExport(t, r.conn, ListKindFavorites, r.id)
	}
	r.account.beforeExport = func([]LocalFavorite) error {
		t.Error("a movie off the list was exported")
		return nil
	}
	if beforeUpsert {
		r.repo.beforeUpsert = func() { r.removeDuringExport(t) }
	} else {
		r.remove(t)
	}
	if fromEvent {
		r.event(t, ListChangeAdded)
	} else {
		syncWithin(t, r.svc, r.conn)
	}
	if r.repo.beforeUpsert != nil {
		t.Fatal("no row was upserted; the case needs a removal before the upsert")
	}
	if st := r.shadowState(t, r.conn.ID, ListKindFavorites, r.id); st.LocalPresent {
		t.Errorf("shadow = %+v, want local_present=false", st)
	}
	r.wantGone(t)
}

// faultyListStore runs afterList once the list was read, and fails presence
// lookups while presenceErr is set.
type faultyListStore struct {
	userstore.UserStore
	afterList   func()
	presenceErr error
}

func (s *faultyListStore) ListFavorites(ctx context.Context, profileID string, limit, offset int) ([]userstore.Favorite, error) {
	favorites, err := s.UserStore.ListFavorites(ctx, profileID, limit, offset)
	runOnce(&s.afterList)
	return favorites, err
}

func (s *faultyListStore) ListFavoritesByMediaItemsForSync(ctx context.Context, profileID, connectionID string, ids []string) (map[string]bool, error) {
	if s.presenceErr != nil {
		return nil, s.presenceErr
	}
	return s.UserStore.ListFavoritesByMediaItemsForSync(ctx, profileID, connectionID, ids)
}

// A presence check that fails says nothing about the item: a late added event
// neither exports it nor records it as listed.
func testAddedEventPresenceFailsDB(t *testing.T) {
	r := newRemovalRace(t, false)
	r.seedPendingExport(t, r.conn, ListKindFavorites, r.id)
	r.remove(t)
	r.svc.WithUserStoreProvider(staticStoreProvider{store: &faultyListStore{UserStore: r.list, presenceErr: errors.New("store unavailable")}})
	r.event(t, ListChangeAdded)
	if len(r.account.listed) != 0 {
		t.Errorf("provider lists %v, want nothing exported", r.account.listed)
	}
	if st := r.shadowState(t, r.conn.ID, ListKindFavorites, r.id); st.LocalPresent || st.RemotePresent {
		t.Errorf("shadow = %+v, want local_present=false remote_present=false", st)
	}
}

// A sync marks what it read as listed. A removal made after the read stays
// recorded even when the store can't be asked again. A batch's removal carries
// the time its transaction began, which can be before the read it commits after.
func testRemovalOfSyncedItemAfterReadDB(t *testing.T, begunBefore bool) {
	r := newRemovalRace(t, false)
	at := time.Now().UTC().Add(-time.Hour)
	r.account.listed["801"] = at
	r.seedShadow(t, r.conn.ID, ListKindFavorites, r.id, "tmdb:801", at)
	store := &faultyListStore{UserStore: r.list, presenceErr: errors.New("store unavailable")}
	store.afterList = func() { r.remove(t) }
	if begunBefore {
		store.afterList = r.beginRemoval(t)
	}
	r.svc.WithUserStoreProvider(staticStoreProvider{store: store})
	if err := r.svc.SyncConnection(t.Context(), r.conn, "scheduled"); err != nil {
		t.Logf("sync with failing presence lookups: %v", err)
	}
	if store.afterList != nil {
		t.Fatal("the list was not read; the case needs a removal after the read")
	}
	if st := r.shadowState(t, r.conn.ID, ListKindFavorites, r.id); st.LocalPresent {
		t.Errorf("shadow = %+v, want local_present=false", st)
	}
	store.presenceErr = nil
	r.wantGone(t)
}

// beginRemoval opens a transaction and returns the removal that ends it, with
// the writes a batch makes.
func (r *removalRace) beginRemoval(t *testing.T) func() {
	t.Helper()
	tx, err := r.pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	return func() {
		if _, err := tx.Exec(t.Context(), `DELETE FROM user_favorites WHERE user_id = $1 AND profile_id = $2 AND media_item_id = $3`,
			r.userID, r.profileID, r.id); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(t.Context(), `UPDATE watch_provider_list_items SET local_present = false, last_removed_local_at = now(), last_error = '' WHERE media_item_id = $1`, r.id); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
}

// The movie is removed in Silo, then added again at the provider. A removal
// event that runs after both must not date the removal after the add.
func testDelayedRemovalKeepsNewerAddDB(t *testing.T) {
	r := newRemovalRace(t, false)
	r.seedShadow(t, r.conn.ID, ListKindFavorites, r.id, "tmdb:801", time.Now().UTC().Add(-time.Hour))
	r.remove(t)
	removed := r.shadowState(t, r.conn.ID, ListKindFavorites, r.id)
	r.account.listed["801"] = time.Now().UTC()

	r.account.removeErr = errors.New("provider unavailable")
	r.event(t, ListChangeRemoved)
	r.account.removeErr = nil
	late := r.shadowState(t, r.conn.ID, ListKindFavorites, r.id)
	if removed.LastRemovedLocalAt == nil || late.LastRemovedLocalAt == nil || !late.LastRemovedLocalAt.Equal(*removed.LastRemovedLocalAt) {
		t.Errorf("removal dated %v, want it to stay at %v", late.LastRemovedLocalAt, removed.LastRemovedLocalAt)
	}

	syncWithin(t, r.svc, r.conn)
	if listed, err := r.list.IsFavorite(t.Context(), r.profileID, r.id); err != nil || !listed {
		t.Errorf("IsFavorite = (%v, %v), want the newer add", listed, err)
	}
	if len(r.account.listed) != 1 || len(r.account.removed) != 0 {
		t.Errorf("provider lists %v and removed %v, want the newer add kept", r.account.listed, r.account.removed)
	}
}

// With SQLite only the added event records a re-add. When it never ran, the
// next sync finds the movie on the list and its row already removed.
func testReaddWithoutEventSQLiteDB(t *testing.T) {
	r := newRemovalRace(t, true)
	r.seedPendingExport(t, r.conn, ListKindFavorites, r.id)
	if err := r.repo.MarkListItemLocalRemoved(t.Context(), r.conn, ListKindFavorites, r.id, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	syncWithin(t, r.svc, r.conn)
	r.wantExported(t, r.conn, ListKindFavorites, r.id)
}

// The item joins the SQLite list after the run found it off the list, and
// before the run settles its row. A row left marked as removed would turn the
// item's own export into a pending removal.
func testReaddWhileSettlingSQLiteDB(t *testing.T) {
	h, _, conn, account := exportOnlySync(t, ListKindFavorites)
	store := userdb.NewSQLiteUserStore(openUserDB(t))
	id := "movie:settle-" + uuid.NewString()
	h.seedMovie(t, id, "Back While Settling")
	h.seedPendingExport(t, conn, ListKindFavorites, id)
	repo := &hookRepo{PostgresRepository: h.repo}
	repo.beforeSettle = func() { addToList(t, store, h.profileID, ListKindFavorites, id) }
	svc := NewService(repo, registryWith(t, account)).
		WithMatcher(byKeyMatcher{}).
		WithUserStoreProvider(staticStoreProvider{store: store})

	syncWithin(t, svc, conn)
	h.wantHeldOut(t, conn, ListKindFavorites, id)
}

// removalOutcome is how sending a removal to the provider went.
type removalOutcome string

const (
	removalAccepted     removalOutcome = "accepted"
	removalResponseLost removalOutcome = "response lost"
	removalFailed       removalOutcome = "failed"
)

// The movie is removed in Silo and added back, and no event reports the re-add.
// The next import may find that the provider carried out Silo's removal, which
// must not take the re-added movie off the list. Once a sync has seen the
// re-add, a removal made at the provider does.
func testReaddAfterRemovalDB(t *testing.T, outcome removalOutcome, incremental bool) {
	r := newRemovalRace(t, false)
	r.account.incremental = incremental
	at := time.Now().UTC().Add(-time.Hour)
	r.account.listed["801"] = at
	r.seedShadow(t, r.conn.ID, ListKindFavorites, r.id, "tmdb:801", at)
	dropped := []RemoteFavorite{{ProviderItemKey: "tmdb:801", Kind: historyimport.KindMovie, Removed: true}}

	r.remove(t)
	if outcome != removalAccepted {
		r.account.removeErr = errors.New("no response")
	}
	r.event(t, ListChangeRemoved)
	r.account.removeErr = nil
	if outcome != removalFailed {
		delete(r.account.listed, "801")
		r.account.changes = dropped
	}
	if st := r.shadowState(t, r.conn.ID, ListKindFavorites, r.id); st.LocalPresent || st.RemotePresent != (outcome != removalAccepted) {
		t.Fatalf("shadow after the removal = %+v, want local_present=false remote_present=%v", st, outcome != removalAccepted)
	}
	addToList(t, r.list, r.profileID, ListKindFavorites, r.id)

	syncWithin(t, r.svc, r.conn)
	if !r.isLocal(t, ListKindFavorites, r.id) {
		t.Fatal("the import removed the re-added movie from the local list")
	}
	if len(r.account.listed) != 1 {
		t.Fatalf("provider lists %v, want the re-added movie", r.account.listed)
	}
	r.wantExported(t, r.conn, ListKindFavorites, r.id)

	delete(r.account.listed, "801")
	r.account.changes = dropped
	syncWithin(t, r.svc, r.conn)
	if r.isLocal(t, ListKindFavorites, r.id) {
		t.Error("the movie is still on the local list after the provider removed it")
	}
	if len(r.account.listed) != 0 {
		t.Errorf("provider lists %v again after removing the movie", r.account.listed)
	}
}

// With SQLite only the removal event records a removal, so it does even when
// it can't check the list. It sends nothing; the next sync does.
func testRemovedEventPresenceFailsSQLiteDB(t *testing.T) {
	r := newRemovalRace(t, true)
	at := time.Now().UTC().Add(-time.Hour)
	r.account.listed["801"] = at
	r.seedShadow(t, r.conn.ID, ListKindFavorites, r.id, "tmdb:801", at)
	store := &faultyListStore{UserStore: r.list, presenceErr: errors.New("store unavailable")}
	r.svc.WithUserStoreProvider(staticStoreProvider{store: store})
	r.remove(t)
	if len(r.account.removed) != 0 {
		t.Errorf("provider removals = %v, want none unchecked", r.account.removed)
	}
	store.presenceErr = nil
	r.wantGone(t)
}

// An export that fails after its item was removed must not put an error on the
// row, which would hold back the removal.
func testExportErrorAfterRemovalDB(t *testing.T) {
	r := newRemovalRace(t, false)
	r.seedShadow(t, r.conn.ID, ListKindFavorites, r.id, "tmdb:801", time.Now().UTC().Add(-time.Hour))
	r.remove(t)
	if err := r.repo.MarkListItemError(t.Context(), r.conn, ListKindFavorites, r.id, "export failed"); err != nil {
		t.Fatal(err)
	}
	pending, err := r.repo.ListPendingListItemRemovals(t.Context(), r.conn.ID, ListKindFavorites, nil, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 || pending[0].MediaItemID != r.id {
		t.Errorf("pending removals = %+v, want the removed movie", pending)
	}
}

// The provider accepts the first movie of an export and rate-limits the second.
// Silo must know it has the first, or removing that movie in Silo is taken for
// one the provider never had, and the next import adds it back.
func testRemovalAfterPartialExportDB(t *testing.T) {
	r := newRemovalRace(t, false)
	other := "movie:other-" + uuid.NewString()
	r.seedMovie(t, other, "Rate Limited")
	r.setTMDBID(t, other, "802")
	r.addLocal(t, ListKindFavorites, other, time.Now().UTC().Add(time.Minute))

	r.account.limitedAt = other
	if err := r.svc.SyncConnection(t.Context(), r.conn, "scheduled"); err == nil {
		t.Fatal("sync succeeded, want it rate limited")
	}
	if _, accepted := r.account.listed["801"]; !accepted || len(r.account.listed) != 1 {
		t.Fatalf("provider lists %v, want only the first movie", r.account.listed)
	}
	if st := r.shadowState(t, r.conn.ID, ListKindFavorites, other); !st.LocalPresent || st.RemotePresent || st.LastError != "" {
		t.Errorf("shadow of the rate-limited movie = %+v, want it still pending", st)
	}
	r.endDeferral(t)

	r.remove(t)
	r.account.limitedAt = ""
	syncWithin(t, r.svc, r.conn)
	if r.isLocal(t, ListKindFavorites, r.id) {
		t.Error("the import added the removed movie back")
	}
	if _, listed := r.account.listed["801"]; listed {
		t.Error("the provider still lists the removed movie")
	}
	r.wantExported(t, r.conn, ListKindFavorites, other)
}

// endDeferral checks that the connection waits out a rate limit, then ends the
// wait.
func (r *removalRace) endDeferral(t *testing.T) {
	t.Helper()
	tag, err := r.pool.Exec(t.Context(), `UPDATE watch_provider_connections SET rate_limited_until = NULL WHERE id = $1::uuid AND rate_limited_until IS NOT NULL`, r.conn.ID)
	if err != nil {
		t.Fatal(err)
	}
	if tag.RowsAffected() != 1 {
		t.Error("the connection was not deferred after the rate limit")
	}
}

// The provider carries out the first removal of an event and rate-limits the
// second. The first movie is then added back, and that export is rate limited
// too. Silo must know the provider dropped the first, or the next import takes
// its absence for a removal made there.
func testReaddAfterPartialRemovalDB(t *testing.T) {
	r := newRemovalRace(t, false)
	other := "movie:other-" + uuid.NewString()
	r.seedMovie(t, other, "Rate Limited")
	r.setTMDBID(t, other, "802")
	at := time.Now().UTC().Add(-time.Hour)
	r.addLocal(t, ListKindFavorites, other, at)
	for id, tmdbID := range map[string]string{r.id: "801", other: "802"} {
		r.account.listed[tmdbID] = at
		r.seedShadow(t, r.conn.ID, ListKindFavorites, id, "tmdb:"+tmdbID, at)
	}

	r.remove(t)
	r.removeLocal(t, ListKindFavorites, other)
	r.account.limitedAt = other
	if err := r.svc.processLocalListEvent(t.Context(), LocalListEvent{
		List: ListKindFavorites, Change: ListChangeRemoved, UserID: r.userID, ProfileID: r.profileID,
		Items: []LocalFavorite{
			{MediaItemID: r.id, ProviderItemKey: "tmdb:801", Kind: historyimport.KindMovie, TMDBID: "801"},
			{MediaItemID: other, ProviderItemKey: "tmdb:802", Kind: historyimport.KindMovie, TMDBID: "802"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if _, kept := r.account.listed["802"]; !kept || len(r.account.listed) != 1 {
		t.Fatalf("provider lists %v, want only the second movie", r.account.listed)
	}

	addToList(t, r.list, r.profileID, ListKindFavorites, r.id)
	r.account.limitedAt = r.id
	r.event(t, ListChangeAdded)
	r.account.limitedAt = ""

	syncWithin(t, r.svc, r.conn)
	if !r.isLocal(t, ListKindFavorites, r.id) {
		t.Error("the import removed the re-added movie from the local list")
	}
	if _, listed := r.account.listed["801"]; !listed || len(r.account.listed) != 1 {
		t.Errorf("provider lists %v, want only the re-added movie", r.account.listed)
	}
}
