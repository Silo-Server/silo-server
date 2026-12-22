package watchsync

import (
	"context"
	"sync"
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

// markHookRepo runs hooks around the first local removal mark, which follows
// the removal event's first presence check.
type markHookRepo struct {
	*PostgresRepository
	once          sync.Once
	before, after func()
}

func (r *markHookRepo) MarkListItemLocalRemoved(ctx context.Context, connectionID string, kind ListKind, mediaItemID string, at time.Time) error {
	first := false
	r.once.Do(func() { first = true })
	if first && r.before != nil {
		r.before()
	}
	err := r.PostgresRepository.MarkListItemLocalRemoved(ctx, connectionID, kind, mediaItemID, at)
	if first && r.after != nil {
		r.after()
	}
	return err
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
	repo := &markHookRepo{PostgresRepository: h.repo}
	if uncommitted {
		repo.before = func() { h.readdCommittingUnderMark(t, id) }
	} else {
		repo.after = func() { addToList(t, store, h.profileID, kind, id) }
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
		for deadline := time.Now().Add(10 * time.Second); !waiting && time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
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
