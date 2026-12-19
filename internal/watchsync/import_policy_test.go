package watchsync

import (
	"context"
	"testing"

	"github.com/Silo-Server/silo-server/internal/userdb"
)

type blockedProviders map[string]bool

func (b blockedProviders) ProviderImportAllowed(_ context.Context, provider string) (bool, error) {
	return !b[provider], nil
}

// A provider an admin blocked for personal import is not read from on the
// next sync, whatever the connection's own import preferences say.
func TestSyncSkipsImportsFromBlockedProvider(t *testing.T) {
	for _, tc := range []struct {
		name      string
		blocked   bool
		wantReads int
	}{{"allowed", false, 1}, {"blocked", true, 0}} {
		t.Run(tc.name, func(t *testing.T) {
			repo := newServiceFakeRepo()
			progressCalled, fetchCalls := false, 0
			provider := rateLimitedImporterStub{progressCalled: &progressCalled, fetchCalls: &fetchCalls}
			service := NewService(repo, registryWith(t, provider)).
				WithMatcher(matchedMatcherStub{mediaItemID: testMovieMediaID}).
				WithWatchState(noopWatchState{}).
				WithUserStoreProvider(staticStoreProvider{store: userdb.NewSQLiteUserStore(openUserDB(t))})
			service.SetImportPolicy(blockedProviders{"trakt": tc.blocked})
			conn := Connection{ID: "conn-1", Provider: "trakt", UserID: 7, ProfileID: "profile-1", AccessToken: testAccessToken, ImportWatchedEnabled: true, ImportProgressEnabled: true}
			repo.connections[connectionKey("trakt", 7, "profile-1")] = conn

			_ = service.SyncConnection(context.Background(), conn, "scheduled")
			if fetchCalls != tc.wantReads || (tc.blocked && progressCalled) {
				t.Fatalf("watched reads = %d, progress read = %v; want %d reads", fetchCalls, progressCalled, tc.wantReads)
			}
			stored := repo.connections[connectionKey("trakt", 7, "profile-1")]
			if !stored.ImportWatchedEnabled || !stored.ImportProgressEnabled {
				t.Fatal("the sync changed the connection's stored import preferences")
			}
		})
	}
}
