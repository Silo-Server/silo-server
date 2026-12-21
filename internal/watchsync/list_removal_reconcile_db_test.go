package watchsync

import (
	"context"
	"os"
	"slices"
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
