package watchsync

import (
	"context"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/historyimport"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// resumePointRepo has a 2400-second copy of every item in library 1, and a
// longer one elsewhere.
type resumePointRepo struct{ *serviceFakeRepo }

func (resumePointRepo) GetMediaDurations(_ context.Context, ids []string, libraryIDs []int) (map[string]float64, error) {
	durations := make(map[string]float64, len(ids))
	for _, id := range ids {
		durations[id] = 9000
		if slices.Equal(libraryIDs, []int{1}) {
			durations[id] = 2400
		}
	}
	return durations, nil
}

// resumePointStore records the resume points an import writes.
type resumePointStore struct {
	userstore.UserStore
	set map[string]float64
}

func (*resumePointStore) ListCompletedHistory(context.Context, userstore.CompletedHistoryQuery) ([]userstore.WatchHistoryEntry, error) {
	return nil, nil
}

func (s *resumePointStore) SetProgressIfNewer(_ context.Context, _, mediaItemID string, position, _ float64, _ bool, _ time.Time) (bool, error) {
	s.set[mediaItemID] = position
	return true, nil
}

type tmdbMatcherStub struct{}

func (tmdbMatcherStub) Match(_ context.Context, record historyimport.Record) (*historyimport.Match, string, error) {
	return &historyimport.Match{MediaItemID: record.TMDBID}, "", nil
}

// resumePointImporter returns a resume point for each title with its pause time.
// onFetch runs while they are being read from the provider.
type resumePointImporter struct {
	historyStubBase
	titles  map[string]time.Time
	onFetch func()
}

func (resumePointImporter) Capabilities() Capabilities { return Capabilities{ImportProgress: true} }

func (p resumePointImporter) FetchProgress(context.Context, ServerConfig, Connection) ([]RemoteProgress, error) {
	if p.onFetch != nil {
		p.onFetch()
	}
	var rows []RemoteProgress
	for title, pausedAt := range p.titles {
		rows = append(rows, RemoteProgress{Kind: historyimport.KindEpisode, TMDBID: title, ProgressPercent: 40, PausedAt: pausedAt})
	}
	return rows, nil
}

// The matcher searches the whole catalog, so a provider's resume point can name
// a title the connection's profile may not open. And the connection can move to
// another provider account while the old account's points are being read.
func TestImportProgressSavesOnlyTheProfilesOwnPoints(t *testing.T) {
	conn := Connection{ID: "conn-1", UserID: 1, ProfileID: "profile-1", Provider: "trakt", ProviderAccountID: "account-a"}
	for name, tc := range map[string]struct {
		switchAccount bool
		want          map[string]float64
	}{
		"skips a title the profile may not open": {want: map[string]float64{"open": 960}},
		"drops a replaced account's points":      {switchAccount: true},
	} {
		t.Run(name, func(t *testing.T) {
			repo := resumePointRepo{newServiceFakeRepo()}
			key := connectionKey(conn.Provider, conn.UserID, conn.ProfileID)
			repo.connections[key] = conn
			paused := time.Date(2026, 12, 1, 20, 0, 0, 0, time.UTC)
			importer := resumePointImporter{titles: map[string]time.Time{"hidden": paused, "open": paused}}
			if tc.switchAccount {
				importer.onFetch = func() {
					moved := conn
					moved.ProviderAccountID = "account-b"
					repo.connections[key] = moved
				}
			}
			store := &resumePointStore{set: map[string]float64{}}
			service := NewService(repo, NewRegistry()).WithMatcher(tmdbMatcherStub{}).WithUserStoreProvider(staticStoreProvider{store: store}).
				WithProfileAccess(func(context.Context, int, string) (ProfileAccess, error) {
					return ProfileAccess{AllowedLibraryIDs: []int{1}, Accessible: func(context.Context, []string) (map[string]bool, error) {
						return map[string]bool{"open": true}, nil
					}}, nil
				})
			result, err := service.ImportProgress(t.Context(), conn, ServerConfig{}, importer)
			if err != nil {
				t.Fatal(err)
			}
			if !maps.Equal(store.set, tc.want) || result.Imported != len(tc.want) || result.Imported+result.Skipped != 2 {
				t.Fatalf("saved %v with result %+v, want %v", store.set, result, tc.want)
			}
			// An account switch waits for this lock.
			if !slices.Equal(repo.ratingLocks, []string{"wait:conn-1"}) {
				t.Fatalf("locks = %v, want one wait for the connection's", repo.ratingLocks)
			}
		})
	}
}
