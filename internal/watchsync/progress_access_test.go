package watchsync

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/historyimport"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

type durationFakeRepo struct {
	*serviceFakeRepo
	durations map[string]float64
}

func (r durationFakeRepo) GetMediaDuration(_ context.Context, mediaItemID string, _ []int) (float64, error) {
	return r.durations[mediaItemID], nil
}

// progressRecordingStore records the resume points an import writes.
type progressRecordingStore struct {
	userstore.UserStore
	set []string
}

func (*progressRecordingStore) ListCompletedHistory(context.Context, userstore.CompletedHistoryQuery) ([]userstore.WatchHistoryEntry, error) {
	return nil, nil
}

func (s *progressRecordingStore) SetProgressIfNewer(_ context.Context, _, mediaItemID string, _, _ float64, _ bool, _ time.Time) (bool, error) {
	s.set = append(s.set, mediaItemID)
	return true, nil
}

type progressImporterStub struct {
	historyStubBase
	rows []RemoteProgress
}

func (progressImporterStub) Capabilities() Capabilities {
	return Capabilities{ImportProgress: true}
}

func (p progressImporterStub) FetchProgress(context.Context, ServerConfig, Connection) ([]RemoteProgress, error) {
	return p.rows, nil
}

// tmdbMatcherStub matches a record to the catalog item its TMDB ID names.
type tmdbMatcherStub struct{}

func (tmdbMatcherStub) Match(_ context.Context, record historyimport.Record) (*historyimport.Match, string, error) {
	return &historyimport.Match{MediaItemID: record.TMDBID}, "", nil
}

// The matcher searches the whole catalog, so a provider's resume point can
// name an episode the connection's profile may not open. It is skipped.
func TestImportProgressKeepsOnlyTitlesTheProfileMayOpen(t *testing.T) {
	repo := durationFakeRepo{serviceFakeRepo: newServiceFakeRepo(), durations: map[string]float64{"episode-open": 2400, "episode-hidden": 2400}}
	conn := Connection{ID: "conn-1", UserID: 1, ProfileID: "profile-1", Provider: "trakt"}
	repo.connections[connectionKey("trakt", 1, "profile-1")] = conn
	store := &progressRecordingStore{}
	service := NewService(repo, NewRegistry()).
		WithMatcher(tmdbMatcherStub{}).
		WithUserStoreProvider(staticStoreProvider{store: store}).
		WithProfileAccess(func(context.Context, int, string) (ProfileAccess, error) {
			return ProfileAccess{Accessible: func(_ context.Context, ids []string) (map[string]bool, error) {
				open := make(map[string]bool, len(ids))
				for _, id := range ids {
					open[id] = id == "episode-open"
				}
				return open, nil
			}}, nil
		})
	paused := time.Date(2026, 12, 1, 20, 0, 0, 0, time.UTC)
	result, err := service.ImportProgress(t.Context(), conn, ServerConfig{}, progressImporterStub{rows: []RemoteProgress{
		{Provider: "trakt", Title: "Open", TMDBID: "episode-open", ProgressPercent: 40, PausedAt: paused},
		{Provider: "trakt", Title: "Hidden", TMDBID: "episode-hidden", ProgressPercent: 40, PausedAt: paused},
	}})
	if err != nil {
		t.Fatalf("ImportProgress: %v", err)
	}
	if !slices.Equal(store.set, []string{"episode-open"}) {
		t.Fatalf("imported resume points for %v, want only episode-open", store.set)
	}
	if result.Imported != 1 || result.Skipped != 1 {
		t.Fatalf("result = %+v, want 1 imported and 1 skipped", result)
	}
}

// switchingImporter moves the connection to another provider account while the
// old account's resume points are being read.
type switchingImporter struct {
	progressImporterStub
	repo *serviceFakeRepo
}

func (p switchingImporter) FetchProgress(ctx context.Context, cfg ServerConfig, conn Connection) ([]RemoteProgress, error) {
	conn.ProviderAccountID = "account-b"
	p.repo.connections[connectionKey(conn.Provider, conn.UserID, conn.ProfileID)] = conn
	return p.progressImporterStub.FetchProgress(ctx, cfg, conn)
}

func TestImportProgressDropsPointsOfAReplacedAccount(t *testing.T) {
	repo := durationFakeRepo{serviceFakeRepo: newServiceFakeRepo(), durations: map[string]float64{"episode": 2400}}
	conn := Connection{ID: "conn-1", UserID: 1, ProfileID: "profile-1", Provider: "trakt", ProviderAccountID: "account-a"}
	store := &progressRecordingStore{}
	service := NewService(repo, NewRegistry()).WithMatcher(tmdbMatcherStub{}).WithUserStoreProvider(staticStoreProvider{store: store})
	importer := switchingImporter{repo: repo.serviceFakeRepo, progressImporterStub: progressImporterStub{rows: []RemoteProgress{
		{Provider: "trakt", TMDBID: "episode", ProgressPercent: 40, PausedAt: time.Date(2026, 12, 1, 20, 0, 0, 0, time.UTC)},
	}}}
	result, err := service.ImportProgress(t.Context(), conn, ServerConfig{}, importer)
	if err != nil {
		t.Fatalf("ImportProgress: %v", err)
	}
	if len(store.set) != 0 || result.Imported != 0 || !slices.Contains(repo.ratingLocks, "wait:conn-1") {
		t.Fatalf("saved %v, result %+v, locks %v; want nothing saved, under the lock an account switch waits for", store.set, result, repo.ratingLocks)
	}
}
