package watchsync

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/historyimport"
)

func TestListLockCanceledWaitDB(t *testing.T) {
	r := newRemovalRace(t, false)
	ctx, stop := context.WithTimeout(t.Context(), 10*time.Second)
	defer stop()
	waitCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	other := NewPostgresRepository(r.pool, r.repo.cipher)
	if err := r.repo.WithListSyncLock(ctx, r.conn.ID, ListKindFavorites, func(ctx context.Context) error {
		done := make(chan error, 1)
		go func() {
			done <- other.WithListSyncLock(waitCtx, r.conn.ID, ListKindFavorites, func(context.Context) error {
				return errors.New("canceled waiter ran the callback")
			})
		}()
		if waited, err := r.waitForListOperationDB(ctx, done); !waited || err != nil {
			t.Fatalf("expected a PostgreSQL lock waiter: %v", err)
		}
		cancel()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Errorf("canceled waiter returned %v", err)
			}
		case <-ctx.Done():
			t.Fatal("canceled waiter still blocked")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := other.WithListSyncLock(ctx, r.conn.ID, ListKindFavorites, func(context.Context) error { return nil }); err != nil {
		t.Fatalf("could not acquire list lock after canceling a waiter and releasing its holder: %v", err)
	}
}

func TestSQLiteListRemovalRecordsAllConnectionsDB(t *testing.T) {
	r := newRemovalRace(t, true)
	at := time.Now().UTC().Add(-time.Hour)
	r.account.listed["801"] = at
	second := &listAccountStub{key: "plugin:5:list", listed: map[string]time.Time{"801": at}}
	secondConn := r.newConnection(t, listConnection(second.key, ListKindFavorites))
	for _, conn := range []Connection{r.conn, secondConn} {
		r.seedShadow(t, conn.ID, ListKindFavorites, r.id, "tmdb:801", at)
	}
	registry := registryWith(t, r.account)
	if err := registry.Register(second); err != nil {
		t.Fatal(err)
	}
	svc := NewService(r.repo, registry).
		WithMatcher(byKeyMatcher{byTMDB: map[string]string{"801": r.id}}).
		WithUserStoreProvider(staticStoreProvider{store: r.list})
	r.removeFavorite(t)
	ctx, stop := context.WithTimeout(t.Context(), 10*time.Second)
	defer stop()
	eventCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	holder := NewPostgresRepository(r.pool, r.repo.cipher)
	if err := holder.WithListSyncLock(ctx, r.conn.ID, ListKindFavorites, func(ctx context.Context) error {
		done := make(chan error, 1)
		go func() {
			done <- svc.processLocalListEvent(eventCtx, LocalListEvent{
				List: ListKindFavorites, Change: ListChangeRemoved, UserID: r.userID, ProfileID: r.profileID,
				Items: []LocalFavorite{{MediaItemID: r.id, Kind: historyimport.KindMovie, TMDBID: "801", ProviderItemKey: "tmdb:801"}},
			})
		}()
		if waited, err := r.waitForListOperationDB(ctx, done); !waited || err != nil {
			t.Fatalf("removal did not wait for the first connection: %v", err)
		}
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Errorf("removal returned %v, want context canceled", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if state := r.shadowState(t, secondConn.ID, ListKindFavorites, r.id); state.LocalPresent || state.LastRemovedLocalAt == nil {
		t.Error("the second connection never recorded the SQLite removal")
	}
	if err := svc.SyncConnection(ctx, secondConn, "scheduled"); err != nil {
		t.Fatal(err)
	}
	if present, err := r.list.IsFavorite(ctx, r.profileID, r.id); err != nil || present {
		t.Errorf("second provider reconciliation restored the SQLite favorite: present=%t err=%v", present, err)
	}
}

type trackingListAccount struct {
	*listAccountStub
	accounts []string
}

func (p *trackingListAccount) ExportFavorites(ctx context.Context, cfg ServerConfig, conn Connection, items []LocalFavorite) (ExportResult, error) {
	p.accounts = append(p.accounts, conn.ProviderAccountID)
	if conn.ProviderAccountID == "new-account" {
		return ExportResult{}, nil
	}
	return p.listAccountStub.ExportFavorites(ctx, cfg, conn, items)
}

func (p *trackingListAccount) FetchFavoritesBatch(ctx context.Context, cfg ServerConfig, conn Connection) (FavoriteImportBatch, error) {
	if conn.ProviderAccountID == "new-account" {
		return FavoriteImportBatch{}, nil
	}
	return p.listAccountStub.FetchFavoritesBatch(ctx, cfg, conn)
}

func TestListConnectionChangesWhileWaitingDB(t *testing.T) {
	for _, scenario := range []string{"disabled/event", "disabled/scheduled", "rebound/event", "rebound/scheduled"} {
		t.Run(scenario, func(t *testing.T) {
			r := newRemovalRace(t, false)
			provider := &trackingListAccount{listAccountStub: r.account}
			svc := NewService(r.repo, registryWith(t, provider)).
				WithMatcher(byKeyMatcher{byTMDB: map[string]string{"801": r.id}}).
				WithUserStoreProvider(staticStoreProvider{store: r.list})
			ctx, stop := context.WithTimeout(t.Context(), 10*time.Second)
			defer stop()
			conn, err := svc.persistConnection(ctx, r.conn.Provider, r.userID, r.profileID, TokenSet{AccessToken: testAccessToken}, ProviderAccount{ID: "old-account"})
			if err != nil {
				t.Fatal(err)
			}
			if strings.HasSuffix(scenario, "/scheduled") {
				disabled := false
				_, err := svc.UpdateConnection(ctx, r.userID, r.profileID, conn.Provider, ConnectionUpdate{ImportFavoritesEnabled: &disabled})
				if err != nil {
					t.Fatal(err)
				}
			}
			holder := NewPostgresRepository(r.pool, r.repo.cipher)
			held := make(chan struct{})
			release := make(chan struct{})
			holderDone := make(chan error, 1)
			go func() {
				holderDone <- holder.WithListSyncLock(ctx, conn.ID, ListKindFavorites, func(ctx context.Context) error {
					close(held)
					select {
					case <-release:
						return nil
					case <-ctx.Done():
						return ctx.Err()
					}
				})
			}()
			select {
			case <-held:
			case err := <-holderDone:
				t.Fatalf("acquire first lock: %v", err)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			operationDone := make(chan error, 1)
			go func() {
				if strings.HasSuffix(scenario, "/scheduled") {
					operationDone <- svc.SyncConnection(ctx, conn, "scheduled")
					return
				}
				operationDone <- svc.processLocalListEvent(ctx, LocalListEvent{
					List: ListKindFavorites, Change: ListChangeAdded, UserID: r.userID, ProfileID: r.profileID,
					Items: []LocalFavorite{{MediaItemID: r.id, Kind: historyimport.KindMovie, TMDBID: "801"}},
				})
			}()
			if waited, waitErr := r.waitForListOperationDB(ctx, operationDone); !waited || waitErr != nil {
				t.Fatalf("operation did not wait for advisory lock: %v", waitErr)
			}
			current := conn
			if strings.HasPrefix(scenario, "rebound/") {
				fresh, err := svc.persistConnection(ctx, r.conn.Provider, r.userID, r.profileID, TokenSet{AccessToken: testAccessToken}, ProviderAccount{ID: "new-account"})
				if err != nil || fresh.ID != conn.ID || fresh.ProviderAccountID != "new-account" {
					t.Fatalf("rebind did not complete on the same ID: %v", err)
				}
				current = fresh
			} else {
				disabled := false
				_, err := svc.UpdateConnection(ctx, r.userID, r.profileID, conn.Provider, ConnectionUpdate{ExportFavoritesEnabled: &disabled})
				if err != nil {
					t.Fatal(err)
				}
			}
			close(release)
			if err := <-holderDone; err != nil {
				t.Fatal(err)
			}
			if err := <-operationDone; err != nil {
				t.Fatal(err)
			}
			if len(provider.accounts) > 0 {
				t.Errorf("provider received a queued export after connection changed, account(s) %v", provider.accounts)
			}
			if strings.HasPrefix(scenario, "rebound/") {
				if err := svc.SyncConnection(ctx, current, "scheduled"); err != nil {
					t.Fatal(err)
				}
				if !r.isLocal(t, ListKindFavorites, r.id) {
					t.Error("the new account's empty provider list deleted the local favorite")
				}
			}
		})
	}
}

func TestListConfirmationDoesNotCrossRebindDB(t *testing.T) {
	for _, change := range []ListChange{ListChangeAdded, ListChangeRemoved} {
		for _, account := range []string{"new-account", "old-account"} {
			t.Run(string(change)+"/"+account, func(t *testing.T) {
				r := newRemovalRace(t, false)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				conn, err := r.svc.persistConnection(ctx, r.conn.Provider, r.userID, r.profileID, TokenSet{AccessToken: testAccessToken}, ProviderAccount{ID: "old-account"})
				if err != nil {
					t.Fatal(err)
				}
				item := LocalFavorite{MediaItemID: r.id, Kind: historyimport.KindMovie, TMDBID: "801", ProviderItemKey: "tmdb:801"}
				if change == ListChangeRemoved {
					at := time.Now().UTC().Add(-time.Hour)
					r.account.listed["801"] = at
					r.seedShadow(t, conn.ID, ListKindFavorites, r.id, item.ProviderItemKey, at)
					r.remove(t)
				}
				var want ListItemState
				r.account.beforeListItem = func(providerCtx context.Context, item LocalFavorite) error {
					fresh, err := r.svc.persistConnection(providerCtx, conn.Provider, r.userID, r.profileID, TokenSet{AccessToken: testAccessToken}, ProviderAccount{ID: "new-account"})
					if err != nil || fresh.ID != conn.ID || fresh.ProviderAccountID != "new-account" {
						t.Fatalf("rebind did not complete on the same ID: %v", err)
					}
					if account == "old-account" {
						fresh, err = r.svc.persistConnection(providerCtx, conn.Provider, r.userID, r.profileID, TokenSet{AccessToken: testAccessToken}, ProviderAccount{ID: account})
						if err != nil || fresh.ID != conn.ID || fresh.ProviderAccountID != account {
							t.Fatalf("rebind back to the original account: %v", err)
						}
					}
					if change == ListChangeRemoved {
						r.seedShadow(t, fresh.ID, ListKindFavorites, r.id, item.ProviderItemKey, time.Now().UTC())
					} else {
						r.seedPendingExport(t, fresh, ListKindFavorites, r.id)
					}
					want = r.shadowState(t, fresh.ID, ListKindFavorites, r.id)
					// The adapter confirms the old request after the account
					// changes and the caller is canceled.
					cancel()
					return nil
				}
				if err := r.svc.processLocalListEvent(ctx, LocalListEvent{
					List: ListKindFavorites, Change: change, UserID: r.userID, ProfileID: r.profileID, Items: []LocalFavorite{item},
				}); err != nil {
					t.Fatal(err)
				}
				if ctx.Err() == nil {
					t.Fatal("the provider never reached the rebind")
				}
				st := r.shadowState(t, conn.ID, ListKindFavorites, r.id)
				if !reflect.DeepEqual(st, want) {
					t.Errorf("confirmation from the previous account changed the shadow: got %+v, want %+v", st, want)
				}
			})
		}
	}
}
