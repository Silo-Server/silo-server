package metadata_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Silo-Server/silo-server/internal/metadata"
	"github.com/Silo-Server/silo-server/internal/taskmanager/tasks"
	"github.com/Silo-Server/silo-server/internal/worker"
)

type oneRefreshCandidate worker.RefreshCandidate

func (c oneRefreshCandidate) FindCandidates(context.Context, int) ([]worker.RefreshCandidate, error) {
	return []worker.RefreshCandidate{worker.RefreshCandidate(c)}, nil
}

type discardProgress struct{}

func (discardProgress) Report(float64, string)        {}
func (discardProgress) SetResultData(json.RawMessage) {}

// A provider that hangs until the refresh reaches its time limit must push the
// target's next refresh back. Otherwise its row stays due at the head of the
// queue, and every claim or page view starts another refresh that hangs. The
// provider may only be busy, so the wait is a day however many attempts the row
// has, while a provider's error keeps the longer schedule. A refresh that its
// task or job stops is no failure: a job at its limit ends every refresh it
// still had queued the same way.
func TestRefreshRecordsOnlyItsOwnTimeout(t *testing.T) {
	const (
		movie, movieID     = metadata.RefreshTargetItem, "movie-1"
		episode, episodeID = metadata.RefreshTargetEpisode, "episode-s05e03"
		day                = 24 * time.Hour
	)
	hang := func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	}
	refreshTask := func(targetType, contentID string) func(context.Context, *metadata.MetadataService) {
		return func(ctx context.Context, s *metadata.MetadataService) {
			finder := oneRefreshCandidate{TargetType: targetType, ContentID: contentID}
			_ = tasks.NewRefreshMetadataTask(finder, s).Execute(ctx, discardProgress{})
		}
	}
	for _, tc := range []struct {
		name                  string
		targetType, contentID string
		provider              func(context.Context) error
		refresh               func(context.Context, *metadata.MetadataService)
		wait                  time.Duration // zero when no failure is recorded
	}{
		{"provider hangs on a movie in the scheduled task", movie, movieID, hang, refreshTask(movie, movieID), day},
		{"provider hangs on an episode in the scheduled task", episode, episodeID, hang, refreshTask(episode, episodeID), day},
		{"provider hangs after a page view", movie, movieID, hang, func(ctx context.Context, s *metadata.MetadataService) {
			_ = s.RequestStaleMetadataRefresh(ctx, movie, movieID)
			// The refresh runs in the background, so outlast its time limit.
			ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
			defer cancel()
			<-ctx.Done()
		}, day},
		{"provider answers with an error", movie, movieID, func(context.Context) error {
			return errors.New("provider unavailable")
		}, refreshTask(movie, movieID), 14 * day},
		{"task canceled", movie, movieID, hang, func(ctx context.Context, s *metadata.MetadataService) {
			ctx, cancel := context.WithCancel(ctx)
			time.AfterFunc(time.Minute, cancel)
			refreshTask(movie, movieID)(ctx, s)
		}, 0},
		{"library refresh job reaches its limit", movie, movieID, hang, func(ctx context.Context, s *metadata.MetadataService) {
			ctx, cancel := context.WithTimeout(ctx, time.Minute)
			defer cancel()
			_ = s.RefreshItemForLibrary(ctx, movieID, 1)
		}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				service, debtOf := metadata.NewFailingRefreshForTest(tc.provider)
				tc.refresh(t.Context(), service)
				debt := debtOf(tc.targetType, tc.contentID)
				var wait time.Duration
				if debt.LastAttemptAt != nil {
					wait = debt.NextRefreshAt.Sub(*debt.LastAttemptAt)
				}
				if wait != tc.wait {
					t.Fatalf("wait after the refresh = %s (error %q), want %s", wait, debt.LastError, tc.wait)
				}
				// A hang can surface as another error, such as nothing found.
				if timedOut := strings.Contains(debt.LastError, "time limit"); timedOut != (tc.wait == day) {
					t.Fatalf("recorded error %q, want it to name the time limit: %t", debt.LastError, tc.wait == day)
				}
			})
		})
	}
}
