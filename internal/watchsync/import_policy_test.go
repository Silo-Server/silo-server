package watchsync

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/historyimport"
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

// errChildProfile stands in for history import's child-profile refusal.
var errChildProfile = errors.New("child profiles can't import watch history on their own")

// childProfiles refuses imports into the profiles it names.
type childProfiles map[string]bool

func (c childProfiles) AdmitPersonalProfile(_ context.Context, _ int, profileID string) error {
	if c[profileID] {
		return errChildProfile
	}
	return nil
}

// A child profile's connection imports nothing on any sync, scheduled or
// queued, whatever its stored preferences say; another profile's does.
func TestSyncSkipsImportsForChildProfile(t *testing.T) {
	for _, tc := range []struct {
		name      string
		child     bool
		wantReads int
	}{{"grown-up", false, 1}, {"child", true, 0}} {
		t.Run(tc.name, func(t *testing.T) {
			repo := newServiceFakeRepo()
			progressCalled, fetchCalls := false, 0
			provider := rateLimitedImporterStub{progressCalled: &progressCalled, fetchCalls: &fetchCalls}
			service := NewService(repo, registryWith(t, provider)).
				WithMatcher(matchedMatcherStub{mediaItemID: testMovieMediaID}).
				WithWatchState(noopWatchState{}).
				WithUserStoreProvider(staticStoreProvider{store: userdb.NewSQLiteUserStore(openUserDB(t))})
			service.SetProfileImportPolicy(childProfiles{"profile-1": tc.child})
			conn := Connection{ID: "conn-1", Provider: "trakt", UserID: 7, ProfileID: "profile-1", AccessToken: testAccessToken, ImportWatchedEnabled: true, ImportProgressEnabled: true}
			repo.connections[connectionKey("trakt", 7, "profile-1")] = conn

			_ = service.SyncConnection(context.Background(), conn, "scheduled")
			if fetchCalls != tc.wantReads || (tc.child && progressCalled) {
				t.Fatalf("watched reads = %d, progress read = %v; want %d reads", fetchCalls, progressCalled, tc.wantReads)
			}
		})
	}
}

// A child profile can't turn an import on; turning one off, and the
// exports and scrobbling, stay its own to change.
func TestUpdateConnectionRefusesImportForChildProfile(t *testing.T) {
	repo := newServiceFakeRepo()
	service := NewService(repo, NewRegistry())
	service.SetProfileImportPolicy(childProfiles{"kid": true})
	repo.connections[connectionKey("trakt", 7, "kid")] = Connection{ID: "conn-kid", Provider: "trakt", UserID: 7, ProfileID: "kid", AccessToken: testAccessToken}
	repo.connections[connectionKey("trakt", 7, "adult")] = Connection{ID: "conn-adult", Provider: "trakt", UserID: 7, ProfileID: "adult", AccessToken: testAccessToken}
	on, off := true, false
	ctx := context.Background()

	for name, update := range map[string]ConnectionUpdate{
		"watched": {ImportWatchedEnabled: &on}, "progress": {ImportProgressEnabled: &on}, "favorites": {ImportFavoritesEnabled: &on},
		"watchlist": {ImportWatchlistEnabled: &on}, "ratings": {ImportRatingsEnabled: &on},
	} {
		if _, err := service.UpdateConnection(ctx, 7, "kid", "trakt", update); !errors.Is(err, errChildProfile) {
			t.Errorf("child turning %s import on: err = %v, want the child refusal", name, err)
		}
	}
	if stored := repo.connections[connectionKey("trakt", 7, "kid")]; importsEnabled(stored) {
		t.Fatalf("a refused update turned an import on: %+v", stored)
	}
	for name, update := range map[string]ConnectionUpdate{
		"import off": {ImportWatchedEnabled: &off}, "scrobble on": {ScrobbleEnabled: &on}, "export on": {ExportWatchedEnabled: &on},
	} {
		if _, err := service.UpdateConnection(ctx, 7, "kid", "trakt", update); errors.Is(err, errChildProfile) {
			t.Errorf("child, %s: refused, want it left to the child", name)
		}
	}
	if _, err := service.UpdateConnection(ctx, 7, "adult", "trakt", ConnectionUpdate{ImportWatchedEnabled: &on}); errors.Is(err, errChildProfile) {
		t.Errorf("grown-up turning an import on: refused")
	}
}

// A manual sync that would import into a child profile is refused before a
// run is admitted; one that only exports and scrobbles goes ahead.
func TestManualSyncRefusesImportForChildProfile(t *testing.T) {
	repo := newServiceFakeRepo()
	progressCalled, fetchCalls := false, 0
	service := NewService(repo, registryWith(t, rateLimitedImporterStub{progressCalled: &progressCalled, fetchCalls: &fetchCalls}))
	service.SetProfileImportPolicy(childProfiles{"kid": true})
	key := connectionKey("trakt", 7, "kid")
	repo.connections[key] = Connection{ID: "conn-kid", Provider: "trakt", UserID: 7, ProfileID: "kid", AccessToken: testAccessToken, ImportWatchedEnabled: true}

	if _, err := service.RequestManualSync(context.Background(), 7, "kid", "trakt"); !errors.Is(err, errChildProfile) {
		t.Fatalf("manual sync importing into a child profile: err = %v, want the child refusal", err)
	}
	if len(repo.syncRuns) != 0 {
		t.Fatalf("a refused manual sync admitted %d runs", len(repo.syncRuns))
	}
	exportOnly := repo.connections[key]
	exportOnly.ImportWatchedEnabled, exportOnly.ExportWatchedEnabled = false, true
	repo.connections[key] = exportOnly
	if _, err := service.RequestManualSync(context.Background(), 7, "kid", "trakt"); errors.Is(err, errChildProfile) {
		t.Fatalf("an export-only manual sync was refused")
	}
}

// A child profile may connect, to export and scrobble, but its new
// connection starts with every import off; another profile's starts with
// them on.
func TestNewConnectionForChildProfileStartsWithoutImports(t *testing.T) {
	service := NewService(newServiceFakeRepo(), NewRegistry())
	service.SetProfileImportPolicy(childProfiles{"kid": true})
	kid, err := service.persistConnection(context.Background(), "test", 1, "kid", TokenSet{AccessToken: "a"}, ProviderAccount{ID: "acct"})
	if err != nil {
		t.Fatal(err)
	}
	if importsEnabled(kid) || !kid.ExportWatchedEnabled || !kid.ScrobbleEnabled {
		t.Fatalf("child's new connection = %+v, want imports off and exports and scrobbling on", kid)
	}
	adult, err := service.persistConnection(context.Background(), "test", 1, "adult", TokenSet{AccessToken: "a"}, ProviderAccount{ID: "acct"})
	if err != nil {
		t.Fatal(err)
	}
	if !adult.ImportWatchedEnabled {
		t.Fatalf("grown-up's new connection = %+v, want imports on", adult)
	}
}

// recordingProfiles is childProfiles that also records which profiles
// started bringing their watch history in.
type recordingProfiles struct {
	childProfiles
	mu       sync.Mutex
	recorded []string
}

func (r *recordingProfiles) RecordWatchHistoryStarted(_ context.Context, _ int, profileID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.recorded = append(r.recorded, profileID)
}

// With personal imports off, or the provider blocked, an import can't be
// turned on; exports can.
func TestUpdateConnectionRefusesImportThePolicyBlocks(t *testing.T) {
	for name, policy := range map[string]ImportPolicy{
		"personal imports off": historyimport.NewPersonalPolicyReader(importSettings{historyimport.SettingPersonalImports: historyimport.PersonalImportsOff}),
		"provider blocked":     blockedProviders{"trakt": true},
	} {
		t.Run(name, func(t *testing.T) {
			repo := newServiceFakeRepo()
			service := NewService(repo, NewRegistry())
			service.SetImportPolicy(policy)
			repo.connections[connectionKey("trakt", 7, "adult")] = Connection{ID: "conn-adult", Provider: "trakt", UserID: 7, ProfileID: "adult", AccessToken: testAccessToken}
			on := true
			if _, err := service.UpdateConnection(context.Background(), 7, "adult", "trakt", ConnectionUpdate{ImportWatchedEnabled: &on}); !errors.Is(err, ErrProviderImportNotAllowed) {
				t.Fatalf("turning an import on: err = %v, want ErrProviderImportNotAllowed", err)
			}
			if _, err := service.UpdateConnection(context.Background(), 7, "adult", "trakt", ConnectionUpdate{ExportWatchedEnabled: &on}); errors.Is(err, ErrProviderImportNotAllowed) {
				t.Fatalf("turning an export on was refused")
			}
		})
	}
}

// With personal imports off, a sync imports nothing, whatever the
// connection's preferences.
func TestSyncSkipsImportsWithPersonalImportsOff(t *testing.T) {
	repo := newServiceFakeRepo()
	progressCalled, fetchCalls := false, 0
	service := NewService(repo, registryWith(t, rateLimitedImporterStub{progressCalled: &progressCalled, fetchCalls: &fetchCalls})).
		WithMatcher(matchedMatcherStub{mediaItemID: testMovieMediaID}).
		WithWatchState(noopWatchState{}).
		WithUserStoreProvider(staticStoreProvider{store: userdb.NewSQLiteUserStore(openUserDB(t))})
	service.SetImportPolicy(historyimport.NewPersonalPolicyReader(importSettings{historyimport.SettingPersonalImports: historyimport.PersonalImportsOff}))
	conn := Connection{ID: "conn-1", Provider: "trakt", UserID: 7, ProfileID: "profile-1", AccessToken: testAccessToken, ImportWatchedEnabled: true, ImportProgressEnabled: true}
	repo.connections[connectionKey("trakt", 7, "profile-1")] = conn
	_ = service.SyncConnection(context.Background(), conn, "scheduled")
	if fetchCalls != 0 || progressCalled {
		t.Fatalf("watched reads = %d, progress read = %v; want none with personal imports off", fetchCalls, progressCalled)
	}
}

// A manual sync of a blocked provider is accepted and runs without its
// imports: the person can't lift the admin's block, and exports go on.
func TestManualSyncOfBlockedProviderRunsWithoutImports(t *testing.T) {
	repo := newServiceFakeRepo()
	progressCalled, fetchCalls := false, 0
	service := NewService(repo, registryWith(t, rateLimitedImporterStub{progressCalled: &progressCalled, fetchCalls: &fetchCalls})).
		WithMatcher(matchedMatcherStub{mediaItemID: testMovieMediaID}).
		WithWatchState(noopWatchState{}).
		WithUserStoreProvider(staticStoreProvider{store: userdb.NewSQLiteUserStore(openUserDB(t))})
	service.SetImportPolicy(blockedProviders{"trakt": true})
	repo.connections[connectionKey("trakt", 7, "profile-1")] = Connection{ID: "conn-1", Provider: "trakt", UserID: 7, ProfileID: "profile-1", AccessToken: testAccessToken, ImportWatchedEnabled: true}

	result, err := service.RequestManualSync(context.Background(), 7, "profile-1", "trakt")
	if err != nil {
		t.Fatalf("manual sync of a blocked provider: %v", err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		repo.syncRunMu.Lock()
		done := false
		for _, run := range repo.syncRuns {
			if run.ID == result.Run.ID && run.Status != string(SyncRunStatusQueued) && run.Status != string(SyncRunStatusRunning) {
				done = true
			}
		}
		repo.syncRunMu.Unlock()
		if done {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the manual sync never finished")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if fetchCalls != 0 || progressCalled {
		t.Fatalf("watched reads = %d, progress read = %v; want none from a blocked provider", fetchCalls, progressCalled)
	}
}

// Turning an import on, or connecting with imports on, starts bringing the
// profile's watch history in and records it; a child profile's connection,
// which starts with imports off, records nothing.
func TestImportStartRecordsWatchHistory(t *testing.T) {
	repo := newServiceFakeRepo()
	progressCalled, fetchCalls := false, 0
	service := NewService(repo, registryWith(t, rateLimitedImporterStub{progressCalled: &progressCalled, fetchCalls: &fetchCalls}))
	profiles := &recordingProfiles{childProfiles: childProfiles{"kid": true}}
	service.SetProfileImportPolicy(profiles)
	ctx := context.Background()

	if _, err := service.persistConnection(ctx, "test", 1, "adult", TokenSet{AccessToken: "a"}, ProviderAccount{ID: "acct"}); err != nil {
		t.Fatal(err)
	}
	if _, err := service.persistConnection(ctx, "test", 1, "kid", TokenSet{AccessToken: "a"}, ProviderAccount{ID: "acct"}); err != nil {
		t.Fatal(err)
	}
	repo.connections[connectionKey("trakt", 1, "later")] = Connection{ID: "conn-later", Provider: "trakt", UserID: 1, ProfileID: "later", AccessToken: testAccessToken}
	on := true
	if _, err := service.UpdateConnection(ctx, 1, "later", "trakt", ConnectionUpdate{ImportWatchedEnabled: &on}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(profiles.recorded, []string{"adult", "later"}) {
		t.Fatalf("recorded = %v, want the grown-up's new connection and the import turned on", profiles.recorded)
	}
}

// importSettings serves the personal import policy's settings.
type importSettings map[string]string

func (s importSettings) Get(_ context.Context, key string) (string, error) { return s[key], nil }
