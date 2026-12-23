package watchsync

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog/reattribute"
	"github.com/Silo-Server/silo-server/internal/historyimport"
	"github.com/Silo-Server/silo-server/internal/secret"
	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

type pgListRemovalHarness struct {
	pool      *pgxpool.Pool
	repo      *PostgresRepository
	store     *pgstore.PostgresUserStore
	userID    int
	profileID string
	mediaIDs  []string
}

func newPGListRemovalHarness(t *testing.T) *pgListRemovalHarness {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	var userID int
	if err := pool.QueryRow(ctx, "INSERT INTO users(username,role) VALUES($1,'user') RETURNING id", "watch-rem-"+uuid.NewString()).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), "DELETE FROM users WHERE id=$1", userID)
	})

	profileID := "rem-p-" + uuid.NewString()[:8]
	if _, err := pool.Exec(ctx, "INSERT INTO user_profiles(user_id,id,name) VALUES($1,$2,'Rem')", userID, profileID); err != nil {
		t.Fatal(err)
	}
	cipher, err := secret.New([]byte("watch-rem-test-key-with-enough-entropy-32b"))
	if err != nil {
		t.Fatal(err)
	}
	userStore, err := pgstore.NewPostgresProvider(pool).ForUser(ctx, userID)
	if err != nil {
		t.Fatal(err)
	}
	pgUserStore, ok := userStore.(*pgstore.PostgresUserStore)
	if !ok {
		t.Fatalf("unexpected store type %T", userStore)
	}
	h := &pgListRemovalHarness{
		pool:      pool,
		repo:      NewPostgresRepository(pool, cipher),
		store:     pgUserStore,
		userID:    userID,
		profileID: profileID,
	}
	t.Cleanup(func() {
		if len(h.mediaIDs) > 0 {
			_, _ = pool.Exec(context.Background(), "DELETE FROM media_items WHERE content_id = ANY($1)", h.mediaIDs)
		}
	})
	return h
}

func (h *pgListRemovalHarness) seedMovie(t *testing.T, id, title string) {
	t.Helper()
	if _, err := h.pool.Exec(t.Context(),
		`INSERT INTO media_items (content_id,type,title,genres) VALUES ($1,'movie',$2,'{}')`,
		id, title,
	); err != nil {
		t.Fatal(err)
	}
	h.mediaIDs = append(h.mediaIDs, id)
}

func (h *pgListRemovalHarness) newConnection(t *testing.T, conn Connection) Connection {
	t.Helper()
	conn.UserID = h.userID
	conn.ProfileID = h.profileID
	conn.AccessToken = testAccessToken
	saved, err := h.repo.UpsertConnection(t.Context(), conn)
	if err != nil {
		t.Fatal(err)
	}
	return saved
}

func (h *pgListRemovalHarness) seedShadow(t *testing.T, connID string, kind ListKind, mediaID, key string, at time.Time) {
	t.Helper()
	if err := h.repo.UpsertListItemStates(t.Context(), []ListItemState{{
		ConnectionID:     connID,
		ListKind:         kind,
		MediaItemID:      mediaID,
		ProviderItemKey:  key,
		Kind:             historyimport.KindMovie,
		RemotePresent:    true,
		LocalPresent:     true,
		LastSeenLocalAt:  &at,
		LastSeenRemoteAt: &at,
	}}); err != nil {
		t.Fatal(err)
	}
}

func (h *pgListRemovalHarness) shadowState(t *testing.T, connID string, kind ListKind, mediaID string) ListItemState {
	t.Helper()
	states, err := h.repo.ListListItemStates(t.Context(), connID, kind)
	if err != nil {
		t.Fatal(err)
	}
	for _, st := range states {
		if st.MediaItemID == mediaID {
			return st
		}
	}
	t.Fatalf("shadow row not found for %s/%s", kind, mediaID)
	return ListItemState{}
}

type byKeyMatcher struct {
	byTMDB map[string]string
}

func (m byKeyMatcher) Match(_ context.Context, record historyimport.Record) (*historyimport.Match, string, error) {
	if id, ok := m.byTMDB[record.TMDBID]; ok {
		return &historyimport.Match{MediaItemID: id}, "", nil
	}
	return nil, "unmatched", nil
}

type watchlistImportRemoverDBStub struct {
	batch   FavoriteImportBatch
	removed *[]string
}

func (watchlistImportRemoverDBStub) Key() string         { return "plugin:4:list" }
func (watchlistImportRemoverDBStub) DisplayName() string { return "List" }
func (watchlistImportRemoverDBStub) AuthMethod() string  { return AuthMethodAPIKey }
func (watchlistImportRemoverDBStub) Capabilities() Capabilities {
	return Capabilities{ImportWatchlist: true, RemoveWatchlist: true}
}
func (p watchlistImportRemoverDBStub) FetchWatchlist(context.Context, ServerConfig, Connection) ([]RemoteFavorite, error) {
	return p.batch.Rows, nil
}
func (p watchlistImportRemoverDBStub) FetchWatchlistBatch(context.Context, ServerConfig, Connection) (FavoriteImportBatch, error) {
	return p.batch, nil
}
func (p watchlistImportRemoverDBStub) RemoveWatchlist(_ context.Context, _ ServerConfig, _ Connection, items []LocalFavorite) (ExportResult, error) {
	ids := make([]string, 0, len(items))
	for _, item := range items {
		ids = append(ids, item.MediaItemID)
	}
	*p.removed = append(*p.removed, ids...)
	return ExportResult{Sent: ids}, nil
}

// TestMissedLocalListRemovalDB verifies that user-initiated favorite and
// watchlist removals durably mark watch_provider_list_items in the same
// PostgreSQL write (even when no realtime list event fires), without inferring
// removal from absence during catalog reattribution or stale orphan shadows,
// and without letting a stale removal clobber a concurrent re-add.
func TestMissedLocalListRemovalDB(t *testing.T) {
	t.Run("missed favorite removal stays removed and reaches provider", testMissedFavoriteRemovalDB)
	t.Run("missed watchlist removal stays removed and reaches provider", testMissedWatchlistRemovalDB)
	t.Run("jellycompat and batch removals mark shadow durably", testJellycompatAndBatchRemovalsDB)
	t.Run("reattribute A to B with differing keys survives two syncs", testReattributeDiffKeysTwoSyncsDB)
	t.Run("concurrent readd beats delayed removal event and sync", testConcurrentReaddBeatsRemovalDB)
	t.Run("one-way import with removals disabled still restores", testOneWayImportRemovalsOffDB)
	t.Run("readd during the removal event", func(t *testing.T) { testReaddDuringRemovalEventDB(t, false, false) })
	t.Run("readd committing during the removal event", func(t *testing.T) { testReaddDuringRemovalEventDB(t, false, true) })
	t.Run("sqlite readd during the removal event", func(t *testing.T) { testReaddDuringRemovalEventDB(t, true, false) })
	for _, sqlite := range []bool{false, true} {
		store := "postgres"
		if sqlite {
			store = "sqlite"
		}
		t.Run(store+" removal during a sync export", func(t *testing.T) { testRemovalDuringExportDB(t, sqlite, false) })
		t.Run(store+" removal during an event export", func(t *testing.T) { testRemovalDuringExportDB(t, sqlite, true) })
		t.Run(store+" removal before a delayed added event", func(t *testing.T) { testRemovalBeforeExportDB(t, sqlite, true, false) })
		t.Run(store+" removal after the added event's check", func(t *testing.T) { testRemovalBeforeExportDB(t, sqlite, true, true) })
		t.Run(store+" removal after the sync read the list", func(t *testing.T) { testRemovalBeforeExportDB(t, sqlite, false, true) })
	}
	t.Run("failed presence check exports nothing", testAddedEventPresenceFailsDB)
	t.Run("removal after the sync read a synced item", func(t *testing.T) { testRemovalOfSyncedItemAfterReadDB(t, false) })
	t.Run("removal begun before the sync read a synced item", func(t *testing.T) { testRemovalOfSyncedItemAfterReadDB(t, true) })
	t.Run("delayed removal event keeps a newer provider add", testDelayedRemovalKeepsNewerAddDB)
	t.Run("sqlite readd without its event is exported", testReaddWithoutEventSQLiteDB)
	for _, incremental := range []bool{false, true} {
		read := "complete read"
		if incremental {
			read = "incremental read"
		}
		for _, outcome := range []removalOutcome{removalAccepted, removalResponseLost, removalFailed} {
			t.Run("readd after a removal, "+string(outcome)+", "+read, func(t *testing.T) { testReaddAfterRemovalDB(t, outcome, incremental) })
		}
	}
	t.Run("sqlite removal event without a presence check", testRemovedEventPresenceFailsSQLiteDB)
	t.Run("late export error leaves a removal pending", testExportErrorAfterRemovalDB)
	t.Run("removal after a partly accepted export", testRemovalAfterPartialExportDB)
	t.Run("readd after a partly accepted removal", testReaddAfterPartialRemovalDB)
	t.Run("canceled sync export", func(t *testing.T) { testCanceledListExportDB(t, false) })
	t.Run("canceled added event", func(t *testing.T) { testCanceledListExportDB(t, true) })
	t.Run("canceled sync removal", func(t *testing.T) { testCanceledListRemovalDB(t, false) })
	t.Run("canceled removed event", func(t *testing.T) { testCanceledListRemovalDB(t, true) })
}

func testMissedFavoriteRemovalDB(t *testing.T) {
	h := newPGListRemovalHarness(t)
	ctx := t.Context()
	movieID := "movie:fav-" + uuid.NewString()
	h.seedMovie(t, movieID, "Fav Movie")

	conn := h.newConnection(t, Connection{
		Provider:                    "plugin:4:list",
		ImportFavoritesEnabled:      true,
		ExportFavoritesEnabled:      true,
		SyncFavoriteRemovalsEnabled: true,
	})
	listedAt := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	if _, err := h.store.AddFavoriteAt(ctx, h.profileID, movieID, listedAt); err != nil {
		t.Fatal(err)
	}
	h.seedShadow(t, conn.ID, ListKindFavorites, movieID, "tmdb:550", listedAt)

	// Simulate a removal whose realtime event never ran (rate-limited, Jellyfin,
	// webhook, or crash before HandleLocalListEvent).
	removedLocally, err := h.store.RemoveFavorite(ctx, h.profileID, movieID)
	if err != nil || !removedLocally {
		t.Fatalf("RemoveFavorite = (%v, %v), want (true, nil)", removedLocally, err)
	}

	var providerRemoved []string
	provider := favoriteImportRemoverStub{
		favoriteBatchProviderStub: favoriteBatchProviderStub{batch: FavoriteImportBatch{
			Rows: []RemoteFavorite{{
				ProviderItemKey: "tmdb:550", Kind: historyimport.KindMovie,
				TMDBID: "550", FavoritedAt: listedAt,
			}},
		}},
		removed: &providerRemoved,
	}
	svc := NewService(h.repo, registryWith(t, provider)).
		WithMatcher(byKeyMatcher{byTMDB: map[string]string{"550": movieID}}).
		WithUserStoreProvider(staticStoreProvider{store: h.store})

	if err := svc.SyncConnection(ctx, conn, "scheduled"); err != nil {
		t.Fatalf("SyncConnection: %v", err)
	}
	isFav, err := h.store.IsFavorite(ctx, h.profileID, movieID)
	if err != nil || isFav {
		t.Fatalf("IsFavorite = (%v, %v), want (false, nil)", isFav, err)
	}
	if !slices.Equal(providerRemoved, []string{movieID}) {
		t.Fatalf("provider removals = %v, want [%s]", providerRemoved, movieID)
	}
	st := h.shadowState(t, conn.ID, ListKindFavorites, movieID)
	if st.LocalPresent || st.RemotePresent {
		t.Fatalf("shadow state = %+v, want local_present=false remote_present=false", st)
	}
}

func testMissedWatchlistRemovalDB(t *testing.T) {
	h := newPGListRemovalHarness(t)
	ctx := t.Context()
	movieID := "movie:wl-" + uuid.NewString()
	h.seedMovie(t, movieID, "Watchlist Movie")

	conn := h.newConnection(t, Connection{
		Provider:                     "plugin:4:list",
		ImportWatchlistEnabled:       true,
		ExportWatchlistEnabled:       true,
		SyncWatchlistRemovalsEnabled: true,
	})
	listedAt := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	if _, err := h.store.AddToWatchlistAt(ctx, h.profileID, movieID, listedAt); err != nil {
		t.Fatal(err)
	}
	h.seedShadow(t, conn.ID, ListKindWatchlist, movieID, "tmdb:551", listedAt)

	removedLocally, err := h.store.RemoveFromWatchlist(ctx, h.profileID, movieID)
	if err != nil || !removedLocally {
		t.Fatalf("RemoveFromWatchlist = (%v, %v), want (true, nil)", removedLocally, err)
	}

	var providerRemoved []string
	provider := watchlistImportRemoverDBStub{
		batch: FavoriteImportBatch{
			Rows: []RemoteFavorite{{
				ProviderItemKey: "tmdb:551", Kind: historyimport.KindMovie,
				TMDBID: "551", FavoritedAt: listedAt,
			}},
		},
		removed: &providerRemoved,
	}
	svc := NewService(h.repo, registryWith(t, provider)).
		WithMatcher(byKeyMatcher{byTMDB: map[string]string{"551": movieID}}).
		WithUserStoreProvider(staticStoreProvider{store: h.store})

	if err := svc.SyncConnection(ctx, conn, "scheduled"); err != nil {
		t.Fatalf("SyncConnection: %v", err)
	}
	inWL, err := h.store.InWatchlist(ctx, h.profileID, movieID)
	if err != nil || inWL {
		t.Fatalf("InWatchlist = (%v, %v), want (false, nil)", inWL, err)
	}
	if !slices.Equal(providerRemoved, []string{movieID}) {
		t.Fatalf("provider removals = %v, want [%s]", providerRemoved, movieID)
	}
	st := h.shadowState(t, conn.ID, ListKindWatchlist, movieID)
	if st.LocalPresent || st.RemotePresent {
		t.Fatalf("shadow state = %+v, want local_present=false remote_present=false", st)
	}
}

func testJellycompatAndBatchRemovalsDB(t *testing.T) {
	h := newPGListRemovalHarness(t)
	ctx := t.Context()
	jfID := "movie:jf-" + uuid.NewString()
	batchFavID := "movie:bf-" + uuid.NewString()
	batchWLID := "movie:bw-" + uuid.NewString()
	h.seedMovie(t, jfID, "Jellyfin Fav")
	h.seedMovie(t, batchFavID, "Batch Fav")
	h.seedMovie(t, batchWLID, "Batch WL")

	conn := h.newConnection(t, Connection{
		Provider:                     "plugin:4:list",
		ExportFavoritesEnabled:       true,
		SyncFavoriteRemovalsEnabled:  true,
		ExportWatchlistEnabled:       true,
		SyncWatchlistRemovalsEnabled: true,
	})
	listedAt := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	for _, id := range []string{jfID, batchFavID} {
		if _, err := h.store.AddFavoriteAt(ctx, h.profileID, id, listedAt); err != nil {
			t.Fatal(err)
		}
		h.seedShadow(t, conn.ID, ListKindFavorites, id, "key-"+id, listedAt)
	}
	if _, err := h.store.AddToWatchlistAt(ctx, h.profileID, batchWLID, listedAt); err != nil {
		t.Fatal(err)
	}
	h.seedShadow(t, conn.ID, ListKindWatchlist, batchWLID, "key-"+batchWLID, listedAt)

	// These writes run in a transaction, whose now() is when it began. An
	// export can finish between that and the removal.
	exportedAt := time.Now().UTC().Add(time.Hour).Truncate(time.Microsecond)
	for id, kind := range map[string]ListKind{jfID: ListKindFavorites, batchFavID: ListKindFavorites, batchWLID: ListKindWatchlist} {
		if err := h.repo.MarkListItemExported(ctx, conn.ID, kind, id, exportedAt); err != nil {
			t.Fatal(err)
		}
	}

	favFalse := false
	if err := h.store.ApplyJellycompatProgress(ctx, h.profileID, userstore.JellycompatProgressEdit{
		MediaItemID: jfID,
		IsFavorite:  &favFalse,
		EventAt:     time.Now().UTC(),
	}); err != nil {
		t.Fatalf("ApplyJellycompatProgress: %v", err)
	}
	if _, removed, err := h.store.UpdateFavoritesBatch(ctx, h.profileID, nil, []string{batchFavID}, time.Now().UTC()); err != nil || !slices.Equal(removed, []string{batchFavID}) {
		t.Fatalf("UpdateFavoritesBatch = (%v, %v), want [%s]", removed, err, batchFavID)
	}
	if _, removed, err := h.store.UpdateWatchlistBatch(ctx, h.profileID, nil, []string{batchWLID}, time.Now().UTC()); err != nil || !slices.Equal(removed, []string{batchWLID}) {
		t.Fatalf("UpdateWatchlistBatch = (%v, %v), want [%s]", removed, err, batchWLID)
	}

	for _, tc := range []struct {
		kind ListKind
		id   string
	}{
		{ListKindFavorites, jfID},
		{ListKindFavorites, batchFavID},
		{ListKindWatchlist, batchWLID},
	} {
		st := h.shadowState(t, conn.ID, tc.kind, tc.id)
		if st.LocalPresent || !st.RemotePresent {
			t.Fatalf("%s/%s shadow = %+v, want local_present=false remote_present=true", tc.kind, tc.id, st)
		}
		if st.LastRemovedLocalAt == nil || st.LastRemovedLocalAt.Before(exportedAt) {
			t.Errorf("%s/%s removal dated %v, want no earlier than the export at %v", tc.kind, tc.id, st.LastRemovedLocalAt, exportedAt)
		}
	}
}

// Reattributing catalog item A -> B with differing provider keys (and leaving
// stale orphan shadow rows) must not cause sync 1 to remove the provider
// favorite or sync 2 to delete the local favorite on B.
func testReattributeDiffKeysTwoSyncsDB(t *testing.T) {
	h := newPGListRemovalHarness(t)
	ctx := t.Context()
	movieA := "movie:reattr-a-" + uuid.NewString()
	movieB := "movie:reattr-b-" + uuid.NewString()
	orphan := "movie:orphan-" + uuid.NewString()
	h.seedMovie(t, movieA, "Old Match")
	h.seedMovie(t, movieB, "New Match")

	conn := h.newConnection(t, Connection{
		Provider:                    "plugin:4:list",
		ImportFavoritesEnabled:      true,
		ExportFavoritesEnabled:      true,
		SyncFavoriteRemovalsEnabled: true,
	})
	listedAt := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	if _, err := h.store.AddFavoriteAt(ctx, h.profileID, movieA, listedAt); err != nil {
		t.Fatal(err)
	}
	h.seedShadow(t, conn.ID, ListKindFavorites, movieA, "tmdb:100", listedAt)
	h.seedShadow(t, conn.ID, ListKindFavorites, orphan, "tmdb:999", listedAt)

	// Reattribute A -> B directly in Postgres, moving user_favorites from A to B.
	tx, err := h.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reattribute.MovePairs(ctx, tx, []reattribute.IDPair{{From: movieA, To: movieB}}); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatalf("reattribute.MovePairs: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	var providerRemoved []string
	provider := favoriteImportRemoverStub{
		favoriteBatchProviderStub: favoriteBatchProviderStub{batch: FavoriteImportBatch{
			Rows: []RemoteFavorite{
				{ProviderItemKey: "tmdb:100", Kind: historyimport.KindMovie, TMDBID: "100", FavoritedAt: listedAt},
				{ProviderItemKey: "tmdb:200", Kind: historyimport.KindMovie, TMDBID: "200", FavoritedAt: listedAt},
				{ProviderItemKey: "tmdb:999", Kind: historyimport.KindMovie, TMDBID: "999", FavoritedAt: listedAt},
			},
		}},
		removed: &providerRemoved,
	}
	svc := NewService(h.repo, registryWith(t, provider)).
		WithMatcher(byKeyMatcher{byTMDB: map[string]string{"200": movieB}}).
		WithUserStoreProvider(staticStoreProvider{store: h.store})

	for syncPass := 1; syncPass <= 2; syncPass++ {
		if err := svc.SyncConnection(ctx, conn, "scheduled"); err != nil {
			t.Fatalf("sync pass %d: %v", syncPass, err)
		}
		if len(providerRemoved) != 0 {
			t.Fatalf("sync pass %d: provider removals = %v, want none", syncPass, providerRemoved)
		}
		isFavB, err := h.store.IsFavorite(ctx, h.profileID, movieB)
		if err != nil || !isFavB {
			t.Fatalf("sync pass %d: movieB IsFavorite = (%v, %v), want (true, nil)", syncPass, isFavB, err)
		}
	}
}

// A concurrent re-add clears any pending local removal atomically, and neither
// a delayed background ListChangeRemoved event nor a direct
// MarkListItemLocalRemoved call can overwrite local_present or send a wrong
// provider removal.
func testConcurrentReaddBeatsRemovalDB(t *testing.T) {
	h := newPGListRemovalHarness(t)
	ctx := t.Context()
	movieID := "movie:readd-" + uuid.NewString()
	h.seedMovie(t, movieID, "Readd Movie")

	conn := h.newConnection(t, Connection{
		Provider:                    "plugin:4:list",
		ImportFavoritesEnabled:      true,
		ExportFavoritesEnabled:      true,
		SyncFavoriteRemovalsEnabled: true,
	})
	listedAt := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	if _, err := h.store.AddFavoriteAt(ctx, h.profileID, movieID, listedAt); err != nil {
		t.Fatal(err)
	}
	h.seedShadow(t, conn.ID, ListKindFavorites, movieID, "tmdb:777", listedAt)

	// User removes then re-adds before the background removal event runs.
	if _, err := h.store.RemoveFavorite(ctx, h.profileID, movieID); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.AddFavorite(ctx, h.profileID, movieID); err != nil {
		t.Fatal(err)
	}
	if st := h.shadowState(t, conn.ID, ListKindFavorites, movieID); !st.LocalPresent {
		t.Fatalf("after re-add shadow = %+v, want local_present=true", st)
	}

	var providerRemoved []string
	provider := favoriteImportRemoverStub{
		favoriteBatchProviderStub: favoriteBatchProviderStub{batch: FavoriteImportBatch{
			Rows: []RemoteFavorite{{
				ProviderItemKey: "tmdb:777", Kind: historyimport.KindMovie,
				TMDBID: "777", FavoritedAt: listedAt,
			}},
		}},
		removed: &providerRemoved,
	}
	svc := NewService(h.repo, registryWith(t, provider)).
		WithMatcher(byKeyMatcher{byTMDB: map[string]string{"777": movieID}}).
		WithUserStoreProvider(staticStoreProvider{store: h.store})

	// Delayed background removal event arrives after the re-add.
	if err := svc.processLocalListEvent(ctx, LocalListEvent{
		List: ListKindFavorites, Change: ListChangeRemoved,
		UserID: h.userID, ProfileID: h.profileID,
		Items: []LocalFavorite{{MediaItemID: movieID, Kind: historyimport.KindMovie, TMDBID: "777"}},
	}); err != nil {
		t.Fatalf("processLocalListEvent: %v", err)
	}
	// Direct MarkListItemLocalRemoved is also guarded against an existing local row.
	if err := h.repo.MarkListItemLocalRemoved(ctx, conn.ID, ListKindFavorites, movieID, time.Now().UTC()); err != nil {
		t.Fatalf("MarkListItemLocalRemoved: %v", err)
	}
	if err := svc.SyncConnection(ctx, conn, "scheduled"); err != nil {
		t.Fatalf("SyncConnection: %v", err)
	}
	if len(providerRemoved) != 0 {
		t.Fatalf("provider removals = %v, want none after re-add", providerRemoved)
	}
	st := h.shadowState(t, conn.ID, ListKindFavorites, movieID)
	if !st.LocalPresent || !st.RemotePresent {
		t.Fatalf("shadow = %+v, want local_present=true remote_present=true", st)
	}
}

func testOneWayImportRemovalsOffDB(t *testing.T) {
	h := newPGListRemovalHarness(t)
	ctx := t.Context()
	movieID := "movie:oneway-" + uuid.NewString()
	h.seedMovie(t, movieID, "One Way Movie")

	conn := h.newConnection(t, Connection{
		Provider:                    "plugin:4:list",
		ImportFavoritesEnabled:      true,
		ExportFavoritesEnabled:      true,
		SyncFavoriteRemovalsEnabled: false,
	})
	listedAt := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	if _, err := h.store.AddFavoriteAt(ctx, h.profileID, movieID, listedAt); err != nil {
		t.Fatal(err)
	}
	h.seedShadow(t, conn.ID, ListKindFavorites, movieID, "tmdb:888", listedAt)

	if _, err := h.store.RemoveFavorite(ctx, h.profileID, movieID); err != nil {
		t.Fatal(err)
	}

	var providerRemoved []string
	provider := favoriteImportRemoverStub{
		favoriteBatchProviderStub: favoriteBatchProviderStub{batch: FavoriteImportBatch{
			Rows: []RemoteFavorite{{
				ProviderItemKey: "tmdb:888", Kind: historyimport.KindMovie,
				TMDBID: "888", FavoritedAt: listedAt,
			}},
		}},
		removed: &providerRemoved,
	}
	svc := NewService(h.repo, registryWith(t, provider)).
		WithMatcher(byKeyMatcher{byTMDB: map[string]string{"888": movieID}}).
		WithUserStoreProvider(staticStoreProvider{store: h.store})

	if err := svc.SyncConnection(ctx, conn, "scheduled"); err != nil {
		t.Fatalf("SyncConnection: %v", err)
	}
	isFav, err := h.store.IsFavorite(ctx, h.profileID, movieID)
	if err != nil || !isFav {
		t.Fatalf("IsFavorite = (%v, %v), want (true, nil) when removal sync is off", isFav, err)
	}
	if len(providerRemoved) != 0 {
		t.Fatalf("provider removals = %v, want none when removal sync is off", providerRemoved)
	}
}

// listAccountStub is a provider account whose favorites and watchlist hold
// listed, so consecutive syncs see what earlier ones changed. Both lists share
// the set; a test enables one of them on its connections.
type listAccountStub struct {
	mu sync.Mutex // protects provider state when two workers share the stub

	key    string
	listed map[string]time.Time // TMDB ID to when it was listed
	// beforeExport runs ahead of each export and can fail it.
	beforeExport func([]LocalFavorite) error
	// beforeListItem can interrupt a batch after earlier items were accepted.
	beforeListItem func(context.Context, LocalFavorite) error
	// removeErr fails every removal while it is set.
	removeErr error
	removed   []string
	// limitedAt is the media item an export or removal is rate limited at,
	// after the provider took the items before it.
	limitedAt string
	// incremental makes each favorites read return only changes.
	incremental bool
	changes     []RemoteFavorite
}

func (p *listAccountStub) Key() string         { return p.key }
func (p *listAccountStub) DisplayName() string { return p.key }
func (p *listAccountStub) AuthMethod() string  { return AuthMethodAPIKey }
func (p *listAccountStub) Capabilities() Capabilities {
	return Capabilities{
		ImportFavorites: true, ExportFavorites: true, RemoveFavorites: true,
		ImportWatchlist: true, ExportWatchlist: true, RemoveWatchlist: true,
	}
}

func (p *listAccountStub) FetchFavorites(context.Context, ServerConfig, Connection) ([]RemoteFavorite, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	rows := make([]RemoteFavorite, 0, len(p.listed))
	for id, at := range p.listed {
		rows = append(rows, RemoteFavorite{ProviderItemKey: "tmdb:" + id, Kind: historyimport.KindMovie, TMDBID: id, FavoritedAt: at})
	}
	return rows, nil
}

func (p *listAccountStub) FetchFavoritesBatch(ctx context.Context, cfg ServerConfig, conn Connection) (FavoriteImportBatch, error) {
	if p.incremental {
		return FavoriteImportBatch{Rows: p.changes, Incremental: true}, nil
	}
	rows, err := p.FetchFavorites(ctx, cfg, conn)
	return FavoriteImportBatch{Rows: rows}, err
}

func (p *listAccountStub) ExportFavorites(ctx context.Context, _ ServerConfig, _ Connection, items []LocalFavorite) (ExportResult, error) {
	if p.beforeExport != nil {
		if err := p.beforeExport(items); err != nil {
			return ExportResult{}, err
		}
	}
	var result ExportResult
	for _, item := range items {
		if err := p.listItemError(ctx, item); err != nil {
			return result, err
		}
		p.mu.Lock()
		p.listed[item.TMDBID] = item.FavoritedAt
		p.mu.Unlock()
		result.Sent = append(result.Sent, item.MediaItemID)
	}
	return result, nil
}

func (p *listAccountStub) RemoveFavorites(ctx context.Context, _ ServerConfig, _ Connection, items []LocalFavorite) (ExportResult, error) {
	if p.removeErr != nil {
		return ExportResult{}, p.removeErr
	}
	var result ExportResult
	for _, item := range items {
		if err := p.listItemError(ctx, item); err != nil {
			return result, err
		}
		p.mu.Lock()
		delete(p.listed, strings.TrimPrefix(item.ProviderItemKey, "tmdb:"))
		p.removed = append(p.removed, item.MediaItemID)
		p.mu.Unlock()
		result.Sent = append(result.Sent, item.MediaItemID)
	}
	return result, nil
}

func (p *listAccountStub) listItemError(ctx context.Context, item LocalFavorite) error {
	if item.MediaItemID == p.limitedAt {
		return RateLimitedError{Provider: p.key, RetryAfter: time.Minute}
	}
	if p.beforeListItem != nil {
		return p.beforeListItem(ctx, item)
	}
	return nil
}

func (p *listAccountStub) FetchWatchlist(ctx context.Context, cfg ServerConfig, conn Connection) ([]RemoteFavorite, error) {
	return p.FetchFavorites(ctx, cfg, conn)
}

func (p *listAccountStub) ExportWatchlist(ctx context.Context, cfg ServerConfig, conn Connection, items []LocalFavorite) (ExportResult, error) {
	return p.ExportFavorites(ctx, cfg, conn, items)
}

func (p *listAccountStub) RemoveWatchlist(ctx context.Context, cfg ServerConfig, conn Connection, items []LocalFavorite) (ExportResult, error) {
	return p.RemoveFavorites(ctx, cfg, conn, items)
}

// listConnection has every flow of one list enabled, and no other list.
func listConnection(provider string, kind ListKind) Connection {
	if kind == ListKindWatchlist {
		return Connection{Provider: provider, ImportWatchlistEnabled: true, ExportWatchlistEnabled: true, SyncWatchlistRemovalsEnabled: true}
	}
	return Connection{Provider: provider, ImportFavoritesEnabled: true, ExportFavoritesEnabled: true, SyncFavoriteRemovalsEnabled: true}
}

func (h *pgListRemovalHarness) setTMDBID(t *testing.T, id, tmdbID string) {
	t.Helper()
	if _, err := h.pool.Exec(t.Context(), "UPDATE media_items SET tmdb_id = NULLIF($2, '') WHERE content_id = $1", id, tmdbID); err != nil {
		t.Fatal(err)
	}
}

func (h *pgListRemovalHarness) addLocal(t *testing.T, kind ListKind, id string, at time.Time) {
	t.Helper()
	add := h.store.AddFavoriteAt
	if kind == ListKindWatchlist {
		add = h.store.AddToWatchlistAt
	}
	if _, err := add(t.Context(), h.profileID, id, at); err != nil {
		t.Fatal(err)
	}
}

func (h *pgListRemovalHarness) removeLocal(t *testing.T, kind ListKind, id string) {
	t.Helper()
	remove := h.store.RemoveFavorite
	if kind == ListKindWatchlist {
		remove = h.store.RemoveFromWatchlist
	}
	if removed, err := remove(t.Context(), h.profileID, id); err != nil || !removed {
		t.Fatalf("remove %s from %s = (%v, %v), want (true, nil)", id, kind, removed, err)
	}
}

func (h *pgListRemovalHarness) isLocal(t *testing.T, kind ListKind, id string) bool {
	t.Helper()
	present := h.store.IsFavorite
	if kind == ListKindWatchlist {
		present = h.store.InWatchlist
	}
	ok, err := present(t.Context(), h.profileID, id)
	if err != nil {
		t.Fatal(err)
	}
	return ok
}

// syncWithin fails the test when a sync does not end on its own.
func syncWithin(t *testing.T, svc *Service, conn Connection) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	err := svc.SyncConnection(ctx, conn, "scheduled")
	if ctx.Err() != nil {
		t.Fatalf("sync of %s did not end: %v", conn.Provider, err)
	}
	if err != nil {
		t.Fatalf("sync of %s: %v", conn.Provider, err)
	}
}

// A pending export the run can't send leaves the pending set, so the sync
// ends, and goes out on a later sync once it can be sent.
func TestUnsendableListExportEndsAndRecoversDB(t *testing.T) {
	t.Run("favorite without provider IDs", func(t *testing.T) { testExportWithoutProviderIDsDB(t, ListKindFavorites) })
	t.Run("watchlist item without provider IDs", func(t *testing.T) { testExportWithoutProviderIDsDB(t, ListKindWatchlist) })
	t.Run("deleted catalog item", testExportOfDeletedCatalogItemDB)
	t.Run("item added during the run with a pending export", testExportOfItemAddedDuringRunDB)
	t.Run("item off the local list is a local removal", testExportOfItemOffLocalListDB)
	t.Run("favorite listed in SQLite", func(t *testing.T) { testExportOfListedItemSQLiteDB(t, ListKindFavorites) })
	t.Run("watchlist item listed in SQLite", func(t *testing.T) { testExportOfListedItemSQLiteDB(t, ListKindWatchlist) })
	t.Run("item added to SQLite while its row settles", testReaddWhileSettlingSQLiteDB)
}

// exportOnlySync connects an account that lists nothing, with import off: what
// an import adds or removes is not under test.
func exportOnlySync(t *testing.T, kind ListKind) (*pgListRemovalHarness, *Service, Connection, *listAccountStub) {
	t.Helper()
	h := newPGListRemovalHarness(t)
	account := &listAccountStub{key: "plugin:4:list", listed: map[string]time.Time{}}
	conn := listConnection(account.key, kind)
	conn.ImportFavoritesEnabled, conn.ImportWatchlistEnabled = false, false
	conn = h.newConnection(t, conn)
	svc := NewService(h.repo, registryWith(t, account)).
		WithMatcher(byKeyMatcher{}).
		WithUserStoreProvider(staticStoreProvider{store: h.store})
	return h, svc, conn, account
}

// seedPendingExport gives the item a row the provider lacks.
func (h *pgListRemovalHarness) seedPendingExport(t *testing.T, conn Connection, kind ListKind, id string) {
	t.Helper()
	at := time.Now().UTC().Add(-time.Hour)
	h.seedShadow(t, conn.ID, kind, id, "tmdb:601", at)
	if err := h.repo.MarkListItemRemoteRemoved(t.Context(), conn.ID, kind, id, at); err != nil {
		t.Fatal(err)
	}
}

func (h *pgListRemovalHarness) wantHeldOut(t *testing.T, conn Connection, kind ListKind, id string) {
	t.Helper()
	if st := h.shadowState(t, conn.ID, kind, id); !st.LocalPresent || st.RemotePresent || st.LastError == "" {
		t.Fatalf("shadow = %+v, want local_present=true remote_present=false with an error", st)
	}
}

func (h *pgListRemovalHarness) wantExported(t *testing.T, conn Connection, kind ListKind, id string) {
	t.Helper()
	if st := h.shadowState(t, conn.ID, kind, id); !st.LocalPresent || !st.RemotePresent || st.LastError != "" {
		t.Fatalf("shadow = %+v, want local_present=true remote_present=true without an error", st)
	}
}

func testExportWithoutProviderIDsDB(t *testing.T, kind ListKind) {
	h, svc, conn, _ := exportOnlySync(t, kind)
	id := "movie:noids-" + uuid.NewString()
	h.seedMovie(t, id, "No IDs")
	h.addLocal(t, kind, id, time.Now().UTC())
	h.seedPendingExport(t, conn, kind, id)

	syncWithin(t, svc, conn)
	h.wantHeldOut(t, conn, kind, id)

	h.setTMDBID(t, id, "601")
	syncWithin(t, svc, conn)
	h.wantExported(t, conn, kind, id)
}

func testExportOfDeletedCatalogItemDB(t *testing.T) {
	h, svc, conn, _ := exportOnlySync(t, ListKindFavorites)
	id := "movie:gone-" + uuid.NewString()
	h.seedMovie(t, id, "Gone")
	h.addLocal(t, ListKindFavorites, id, time.Now().UTC())
	h.seedPendingExport(t, conn, ListKindFavorites, id)
	if _, err := h.pool.Exec(t.Context(), "DELETE FROM media_items WHERE content_id = $1", id); err != nil {
		t.Fatal(err)
	}
	if !h.isLocal(t, ListKindFavorites, id) {
		t.Fatal("the favorite left with its catalog item; the case needs it to stay")
	}

	syncWithin(t, svc, conn)
	h.wantHeldOut(t, conn, ListKindFavorites, id)

	h.seedMovie(t, id, "Back")
	h.setTMDBID(t, id, "601")
	syncWithin(t, svc, conn)
	h.wantExported(t, conn, ListKindFavorites, id)
}

func testExportOfItemAddedDuringRunDB(t *testing.T) {
	h, svc, conn, account := exportOnlySync(t, ListKindFavorites)
	first, second := "movie:first-"+uuid.NewString(), "movie:second-"+uuid.NewString()
	for id, tmdbID := range map[string]string{first: "611", second: "612"} {
		h.seedMovie(t, id, id)
		h.setTMDBID(t, id, tmdbID)
	}
	h.addLocal(t, ListKindFavorites, first, time.Now().UTC())
	added := false
	account.beforeExport = func(items []LocalFavorite) error {
		if items[0].MediaItemID == second {
			t.Error("the earlier snapshot should not export the later addition")
			return errors.New("provider unavailable")
		}
		if added {
			return nil
		}
		added = true
		h.addLocal(t, ListKindFavorites, second, time.Now().UTC())
		h.seedPendingExport(t, conn, ListKindFavorites, second)
		return nil
	}

	syncWithin(t, svc, conn)
	h.wantExported(t, conn, ListKindFavorites, first)
	h.wantHeldOut(t, conn, ListKindFavorites, second)

	account.beforeExport = nil
	syncWithin(t, svc, conn)
	h.wantExported(t, conn, ListKindFavorites, second)
}

func testExportOfItemOffLocalListDB(t *testing.T) {
	h, svc, conn, _ := exportOnlySync(t, ListKindFavorites)
	id := "movie:off-" + uuid.NewString()
	h.seedMovie(t, id, "Off")
	h.seedPendingExport(t, conn, ListKindFavorites, id)

	syncWithin(t, svc, conn)
	// A row left local_present would hold back the removal of another item
	// that shares its provider key.
	if st := h.shadowState(t, conn.ID, ListKindFavorites, id); st.LocalPresent || st.LastError != "" {
		t.Fatalf("shadow = %+v, want local_present=false without an error", st)
	}
}

// An item that leaves one provider's list leaves the local list, but that is
// not a removal made in Silo: another provider that still lists it keeps it.
// A removal made in Silo reaches every provider whose removals sync.
func TestImportedListRemovalStaysOnItsConnectionDB(t *testing.T) {
	for _, kind := range []ListKind{ListKindFavorites, ListKindWatchlist} {
		t.Run(string(kind), func(t *testing.T) {
			h := newPGListRemovalHarness(t)
			id := "movie:two-" + uuid.NewString()
			h.seedMovie(t, id, "Two Providers")
			h.setTMDBID(t, id, "701")
			at := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
			h.addLocal(t, kind, id, at)

			reg := NewRegistry()
			accounts := make([]*listAccountStub, 0, 3)
			conns := make([]Connection, 0, 3)
			for _, key := range []string{"plugin:1:source", "plugin:2:other", "plugin:3:keeps"} {
				account := &listAccountStub{key: key, listed: map[string]time.Time{"701": at}}
				if err := reg.Register(account); err != nil {
					t.Fatal(err)
				}
				conn := listConnection(key, kind)
				if key == "plugin:3:keeps" {
					// Exports only, with removals off.
					conn = Connection{Provider: key, ExportFavoritesEnabled: conn.ExportFavoritesEnabled, ExportWatchlistEnabled: conn.ExportWatchlistEnabled}
				}
				conn = h.newConnection(t, conn)
				h.seedShadow(t, conn.ID, kind, id, "tmdb:701", at)
				accounts, conns = append(accounts, account), append(conns, conn)
			}
			source, other, keeps := accounts[0], accounts[1], accounts[2]
			svc := NewService(h.repo, reg).
				WithMatcher(byKeyMatcher{byTMDB: map[string]string{"701": id}}).
				WithUserStoreProvider(staticStoreProvider{store: h.store})

			delete(source.listed, "701")
			syncWithin(t, svc, conns[0])
			if h.isLocal(t, kind, id) {
				t.Fatal("item is still on the local list after the source provider dropped it")
			}
			if st := h.shadowState(t, conns[0].ID, kind, id); st.LocalPresent || st.RemotePresent {
				t.Fatalf("source shadow = %+v, want local_present=false remote_present=false", st)
			}
			for _, conn := range conns[1:] {
				if st := h.shadowState(t, conn.ID, kind, id); !st.LocalPresent || !st.RemotePresent {
					t.Fatalf("%s shadow = %+v, want it unchanged by the source's import", conn.Provider, st)
				}
			}

			for pass := range 3 {
				for _, conn := range []Connection{conns[1], conns[2], conns[0]} {
					syncWithin(t, svc, conn)
				}
				for _, account := range accounts {
					if len(account.removed) != 0 {
						t.Fatalf("pass %d: %s removals = %v, want none", pass, account.key, account.removed)
					}
				}
				if !h.isLocal(t, kind, id) {
					t.Fatalf("pass %d: item is off the local list while %s lists it", pass, other.key)
				}
			}

			h.removeLocal(t, kind, id)
			for range 2 {
				for _, conn := range conns {
					syncWithin(t, svc, conn)
				}
			}
			for _, account := range []*listAccountStub{source, other} {
				if !slices.Equal(account.removed, []string{id}) {
					t.Errorf("%s removals = %v, want [%s]", account.key, account.removed, id)
				}
			}
			if len(keeps.removed) != 0 {
				t.Errorf("%s removals = %v, want none with removals off", keeps.key, keeps.removed)
			}
			if h.isLocal(t, kind, id) {
				t.Error("item removed in Silo is back on the local list")
			}
		})
	}
}
