package watchsync

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/historyimport"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

type rebindingListReader struct {
	*listAccountStub
	read func(context.Context, Connection) (FavoriteImportBatch, error)
}

func (p *rebindingListReader) FetchFavoritesBatch(ctx context.Context, _ ServerConfig, conn Connection) (FavoriteImportBatch, error) {
	return p.read(ctx, conn)
}

func TestListRebindStateDB(t *testing.T) {
	for _, scenario := range []string{"confirmed-shadow-before-rebind", "old-import-pending-at-rebind", "old-import-pending-at-aba", "old-failed-export-pending-at-rebind", "old-failed-export-pending-at-aba"} {
		t.Run(scenario, func(t *testing.T) {
			r := newRemovalRace(t, false)
			ctx, stop := context.WithTimeout(t.Context(), 10*time.Second)
			defer stop()
			reader := &rebindingListReader{listAccountStub: r.account}
			svc := NewService(r.repo, registryWith(t, reader)).
				WithMatcher(byKeyMatcher{byTMDB: map[string]string{"801": r.id}}).
				WithUserStoreProvider(staticStoreProvider{store: r.list})
			bind := func(account string) Connection {
				t.Helper()
				conn, err := svc.persistConnection(ctx, r.conn.Provider, r.userID, r.profileID, TokenSet{AccessToken: testAccessToken}, ProviderAccount{ID: account})
				if err != nil || conn.ID != r.conn.ID || conn.ProviderAccountID != account {
					t.Fatalf("persist binding %s: %v", account, err)
				}
				return conn
			}
			old := bind("old-account")
			if scenario == "old-failed-export-pending-at-rebind" || scenario == "old-failed-export-pending-at-aba" {
				disabled := false
				if _, err := svc.UpdateConnection(ctx, r.userID, r.profileID, old.Provider, ConnectionUpdate{ImportFavoritesEnabled: &disabled}); err != nil {
					t.Fatal(err)
				}
				old.ImportFavoritesEnabled = false
				failure := errors.New("old account rejected the export")
				r.account.beforeExport = func([]LocalFavorite) error {
					fresh := bind("new-account")
					if scenario == "old-failed-export-pending-at-aba" {
						fresh = bind("old-account")
					}
					r.seedPendingExport(t, fresh, ListKindFavorites, r.id)
					return failure
				}
				_ = svc.SyncConnection(ctx, old, "scheduled")
				state := r.shadowState(t, old.ID, ListKindFavorites, r.id)
				if state.LastError == failure.Error() {
					t.Fatal("the old request changed the rebound account's shadow error")
				}
				return
			}

			conn := old
			if scenario == "confirmed-shadow-before-rebind" {
				seedRebindListState(t, r, old)
				conn = bind("new-account")
				checkRebindListReset(t, r, conn)
			} else {
				r.remove(t)
			}
			read := false
			reader.read = func(_ context.Context, reading Connection) (FavoriteImportBatch, error) {
				read = true
				if reading.ProviderAccountID == "old-account" {
					bind("new-account")
					if scenario == "old-import-pending-at-aba" {
						bind("old-account")
					}
					return FavoriteImportBatch{Rows: []RemoteFavorite{{
						Kind: historyimport.KindMovie, TMDBID: "801", ProviderItemKey: "tmdb:801", FavoritedAt: time.Now(),
					}}}, nil
				}
				return FavoriteImportBatch{}, nil
			}
			_ = svc.SyncConnection(ctx, conn, "scheduled")
			if !read {
				t.Fatal("the sync never fetched favorites")
			}
			wantPresent := scenario == "confirmed-shadow-before-rebind"
			if present := r.isLocal(t, ListKindFavorites, r.id); present != wantPresent {
				t.Fatalf("local favorite after rebind: present=%t, want %t", present, wantPresent)
			}
		})
	}
}

func seedRebindListState(t *testing.T, r *removalRace, conn Connection) {
	t.Helper()
	stamp := time.Now().UTC().Add(-time.Hour)
	r.seedShadow(t, conn.ID, ListKindFavorites, r.id, "tmdb:801", stamp)
	r.seedShadow(t, conn.ID, ListKindWatchlist, r.id, "tmdb:801", stamp)
	if err := r.repo.UpdateConnectionSyncState(t.Context(), conn.ID, ConnectionSyncUpdate{
		LastFavoritesSyncAt: &stamp, LastWatchlistSyncAt: &stamp,
		SyncCursors: map[string]string{pluginFavoritesCursorKey: "old-favorites", pluginWatchlistCursorKey: "old-watchlist", pluginWatchedCursorKey: "unrelated"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := r.repo.MarkWatchlistTitlesSince(t.Context(), conn.ID); err != nil {
		t.Fatal(err)
	}
}

func checkRebindListReset(t *testing.T, r *removalRace, conn Connection) {
	t.Helper()
	if conn.SyncCursors[pluginFavoritesCursorKey] != "" || conn.SyncCursors[pluginWatchlistCursorKey] != "" ||
		conn.SyncCursors[pluginWatchedCursorKey] != "unrelated" || conn.LastFavoritesSyncAt != nil || conn.LastWatchlistSyncAt != nil {
		t.Error("rebind did not reset just the list cursors and timestamps")
	}
	for _, kind := range []ListKind{ListKindFavorites, ListKindWatchlist} {
		if rows, err := r.repo.ListListItemStates(t.Context(), conn.ID, kind); err != nil || len(rows) != 0 {
			t.Errorf("shadow for %s survived rebind: %d rows, %v", kind, len(rows), err)
		}
	}
	if since, err := r.repo.WatchlistTitlesSince(t.Context(), conn.ID); err != nil || since != nil {
		t.Errorf("watchlist bootstrap survived rebind: %v, %v", since, err)
	}
}

type listApplyMatcher struct {
	match func(context.Context, historyimport.Record) (*historyimport.Match, string, error)
}

func (m listApplyMatcher) Match(ctx context.Context, record historyimport.Record) (*historyimport.Match, string, error) {
	return m.match(ctx, record)
}

func TestListApplyAndRebindUseOneConnectionPoolDB(t *testing.T) {
	r := newRemovalRace(t, false)
	r.remove(t)
	ctx, stop := context.WithTimeout(t.Context(), 15*time.Second)
	defer stop()
	config := r.pool.Config()
	config.MinConns, config.MaxConns = 0, 1
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	repo := NewPostgresRepository(pool, r.repo.cipher)
	reader := &rebindingListReader{listAccountStub: r.account, read: func(context.Context, Connection) (FavoriteImportBatch, error) {
		return FavoriteImportBatch{Rows: []RemoteFavorite{{
			Kind: historyimport.KindMovie, TMDBID: "801", ProviderItemKey: "tmdb:801", FavoritedAt: time.Now(),
		}}}, nil
	}}
	matching := make(chan struct{})
	resume, release := context.WithCancel(ctx)
	defer release()
	svc := NewService(repo, registryWith(t, reader)).
		WithUserStoreProvider(pgstore.NewPostgresProvider(pool)).
		WithMatcher(listApplyMatcher{match: func(ctx context.Context, _ historyimport.Record) (*historyimport.Match, string, error) {
			close(matching)
			<-resume.Done()
			return &historyimport.Match{MediaItemID: r.id}, "", ctx.Err()
		}})
	rebind := func(svc *Service, account string) (Connection, error) {
		return svc.persistConnection(ctx, r.conn.Provider, r.userID, r.profileID, TokenSet{AccessToken: testAccessToken}, ProviderAccount{ID: account})
	}
	old, err := rebind(svc, "old-account")
	if err != nil {
		t.Fatal(err)
	}
	syncDone := make(chan error, 1)
	go func() { syncDone <- svc.SyncConnection(ctx, old, "scheduled") }()
	select {
	case <-matching:
	case err := <-syncDone:
		t.Fatalf("sync returned before matching the import: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	other := NewService(NewPostgresRepository(pool, r.repo.cipher), registryWith(t, reader))
	rebindDone := make(chan error, 1)
	go func() {
		_, err := rebind(other, "new-account")
		rebindDone <- err
	}()
	// The rebind uses another repository, so PostgreSQL sees the wait.
	key := fmt.Sprintf("%d:%q:%q", old.UserID, old.ProfileID, old.Provider)
	waited, err := waitForAdvisoryLockDB(ctx, pool, key, rebindDone)
	release()
	if err != nil {
		t.Fatal(err)
	}
	if !waited {
		t.Error("rebind completed before the import released its write guard")
	} else if err := <-rebindDone; err != nil {
		t.Fatal(err)
	}
	if err := <-syncDone; err != nil {
		t.Fatal(err)
	}
	if current, _, err := repo.GetConnectionByID(ctx, old.ID); err != nil || current.ProviderAccountID != "new-account" {
		t.Fatalf("rebind did not finish: %v", err)
	}
}

func waitForAdvisoryLockDB(ctx context.Context, pool *pgxpool.Pool, key string, done <-chan error) (bool, error) {
	poll := time.NewTicker(10 * time.Millisecond)
	defer poll.Stop()
	for {
		select {
		case err := <-done:
			return false, err
		case <-ctx.Done():
			return false, ctx.Err()
		case <-poll.C:
			var waiting bool
			err := pool.QueryRow(ctx, `SELECT EXISTS (
				SELECT FROM pg_locks WHERE locktype = 'advisory' AND NOT granted
				  AND database = (SELECT oid FROM pg_database WHERE datname = current_database())
				  AND objid::bigint = (hashtext($1)::bigint & 4294967295)
			)`, key).Scan(&waiting)
			if err != nil || waiting {
				return waiting, err
			}
		}
	}
}
