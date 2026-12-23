package watchsync

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/historyimport"
)

func TestListSideEffectsDoNotCrossRebindBackDB(t *testing.T) {
	t.Run("rate-limit", testListRateLimitDoesNotCrossRebindBackDB)
	t.Run("credential-rotation", testListCredentialRotationDoesNotCrossRebindBackDB)
}

func testListRateLimitDoesNotCrossRebindBackDB(t *testing.T) {
	r := newRemovalRace(t, false)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	reader := &rebindingListReader{listAccountStub: r.account}
	svc := NewService(r.repo, registryWith(t, reader)).
		WithMatcher(byKeyMatcher{byTMDB: map[string]string{"801": r.id}}).
		WithUserStoreProvider(staticStoreProvider{store: r.list})
	bind := func(account string) Connection {
		t.Helper()
		conn, err := svc.persistConnection(ctx, r.conn.Provider, r.userID, r.profileID,
			TokenSet{AccessToken: testAccessToken}, ProviderAccount{ID: account})
		if err != nil {
			t.Fatal(err)
		}
		return conn
	}
	old := bind("old-account")
	sibling := newPGListRemovalHarness(t).newConnection(t, Connection{Provider: old.Provider, ProviderAccountID: old.ProviderAccountID})
	var rebound bool
	reader.read = func(_ context.Context, _ Connection) (FavoriteImportBatch, error) {
		bind("other-account")
		bind("old-account")
		rebound = true
		return FavoriteImportBatch{}, RateLimitedError{Provider: r.conn.Provider, RetryAfter: time.Hour}
	}
	_ = svc.SyncConnection(ctx, old, "scheduled")
	got, ok, err := r.repo.GetConnectionByID(ctx, old.ID)
	if err != nil || !ok || !rebound || got.ListBindingGeneration == old.ListBindingGeneration {
		t.Fatalf("failed to exercise rebind-back: rebound=%t found=%t err=%v", rebound, ok, err)
	}
	if got.RateLimitedUntil != nil || strings.Contains(got.LastError, "sync deferred") {
		t.Errorf("stale list rate limit deferred the rebound binding: until=%v error=%q", got.RateLimitedUntil, got.LastError)
	}
	if sibling, _, err := r.repo.GetConnectionByID(ctx, sibling.ID); err != nil || sibling.RateLimitedUntil != nil {
		t.Errorf("stale list rate limit deferred the sibling binding: until=%v err=%v", sibling.RateLimitedUntil, err)
	}
	if err := svc.deferRateLimitedConnection(ctx, got, RateLimitedError{Provider: got.Provider, RetryAfter: time.Hour}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{got.ID, sibling.ID} {
		if conn, _, err := r.repo.GetConnectionByID(ctx, id); err != nil || conn.RateLimitedUntil == nil {
			t.Errorf("current list rate limit did not defer %s: %v", id, err)
		}
	}
}

type stalledListSignIn struct {
	Repository
	resume func()
}

func (r stalledListSignIn) GetConnection(ctx context.Context, provider string, userID int, profileID string) (Connection, bool, error) {
	conn, ok, err := r.Repository.GetConnection(ctx, provider, userID, profileID)
	if err == nil && ok {
		r.resume()
	}
	return conn, ok, err
}

func TestListConcurrentSignInDB(t *testing.T) {
	t.Run("concurrent-sign-ins", testConcurrentListSignInsDB)
	t.Run("disconnect-during-sign-in", testDisconnectedListSignInGetsNewIDDB)
}

func testConcurrentListSignInsDB(t *testing.T) {
	r := newRemovalRace(t, false)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	registry := registryWith(t, r.account)
	svc := NewService(r.repo, registry)
	bind := func(s *Service, account string) Connection {
		t.Helper()
		conn, err := s.persistConnection(ctx, r.conn.Provider, r.userID, r.profileID,
			TokenSet{AccessToken: testAccessToken}, ProviderAccount{ID: account})
		if err != nil {
			t.Fatal(err)
		}
		return conn
	}
	old := bind(svc, "old-account")
	seedRebindListState(t, r, old)
	progressAt := time.Now().UTC().Truncate(time.Microsecond)
	stalled := NewService(stalledListSignIn{Repository: r.repo, resume: func() {
		fresh := bind(svc, "other-account")
		checkRebindListReset(t, r, fresh)
		if err := r.repo.UpdateConnectionSyncState(ctx, fresh.ID, ConnectionSyncUpdate{
			LastProgressSyncAt: &progressAt,
			SyncCursors:        map[string]string{pluginProgressCursorKey: "new-progress"},
		}); err != nil {
			t.Fatal(err)
		}
	}}, registry)
	reconnected := bind(stalled, "other-account")
	checkRebindListReset(t, r, reconnected)
	if reconnected.SyncCursors[pluginProgressCursorKey] != "new-progress" ||
		reconnected.LastProgressSyncAt == nil || !reconnected.LastProgressSyncAt.Equal(progressAt) {
		t.Error("sign-in overwrote progress recorded on the current binding")
	}
}

func testDisconnectedListSignInGetsNewIDDB(t *testing.T) {
	r := newRemovalRace(t, false)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	registry := registryWith(t, r.account)
	svc := NewService(r.repo, registry)
	disconnect := func() {
		t.Helper()
		if err := svc.DeleteConnection(ctx, r.userID, r.profileID, r.conn.Provider); err != nil {
			t.Fatal(err)
		}
	}
	bind := func(s *Service) (Connection, error) {
		return s.persistConnection(ctx, r.conn.Provider, r.userID, r.profileID,
			TokenSet{AccessToken: testAccessToken}, ProviderAccount{ID: "old-account"})
	}
	disconnect()
	old, err := bind(svc)
	if err != nil {
		t.Fatal(err)
	}
	stalled := NewService(stalledListSignIn{Repository: r.repo, resume: disconnect}, registry)
	fresh, err := bind(stalled)
	if err != nil {
		t.Fatal(err)
	}
	if fresh.ID == old.ID {
		t.Error("sign-in reused the deleted connection ID")
	}
}

func testListCredentialRotationDoesNotCrossRebindBackDB(t *testing.T) {
	r := newRemovalRace(t, false)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	svc := NewService(r.repo, registryWith(t, r.account))
	bind := func(account string) Connection {
		t.Helper()
		conn, err := svc.persistConnection(ctx, r.conn.Provider, r.userID, r.profileID,
			TokenSet{AccessToken: testAccessToken}, ProviderAccount{ID: account})
		if err != nil {
			t.Fatal(err)
		}
		return conn
	}
	old := bind("old-account")
	bind("other-account")
	fresh := bind("old-account")
	if fresh.ListBindingGeneration == old.ListBindingGeneration {
		t.Fatal("fixture did not change the binding generation")
	}
	rotated := old
	rotated.AccessToken = "synthetic-rotation-reply"
	if _, err := r.repo.UpdateConnectionTokens(ctx, old, rotated); !errors.Is(err, ErrStaleConnection) {
		t.Errorf("credential reply from the prior binding returned %v, want stale connection", err)
	}
}

func TestListRemovalPersistsDuringBindingWaitDB(t *testing.T) {
	r := newRemovalRace(t, true)
	at := time.Now().UTC().Add(-time.Hour)
	r.account.listed["801"] = at
	r.seedShadow(t, r.conn.ID, ListKindFavorites, r.id, "tmdb:801", at)
	svc := NewService(r.repo, registryWith(t, r.account)).
		WithMatcher(byKeyMatcher{byTMDB: map[string]string{"801": r.id}}).
		WithUserStoreProvider(staticStoreProvider{store: r.list})
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	r.removeFavorite(t)
	holder := NewPostgresRepository(r.pool, r.repo.cipher)
	if err := holder.WithListBinding(ctx, r.conn, func(context.Context) error {
		eventCtx, stopDispatch := context.WithCancel(ctx)
		stopDispatch()
		err := svc.processLocalListEvent(eventCtx, LocalListEvent{
			List: ListKindFavorites, Change: ListChangeRemoved,
			UserID: r.userID, ProfileID: r.profileID,
			Items: []LocalFavorite{{MediaItemID: r.id, Kind: historyimport.KindMovie, TMDBID: "801", ProviderItemKey: "tmdb:801"}},
		})
		if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if state := r.shadowState(t, r.conn.ID, ListKindFavorites, r.id); state.LocalPresent || state.LastRemovedLocalAt == nil {
		t.Error("SQLite removal never reached the shadow")
	}
	if err := svc.SyncConnection(ctx, r.conn, "scheduled"); err != nil {
		t.Fatal(err)
	}
	if present, err := r.list.IsFavorite(ctx, r.profileID, r.id); err != nil || present {
		t.Errorf("the next sync restored the SQLite favorite: present=%t err=%v", present, err)
	}
}
