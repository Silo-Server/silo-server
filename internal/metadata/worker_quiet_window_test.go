package metadata

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/models"
)

// rejectingMovieQueue is a movie queue whose listed items are rejected rows
// still waiting out their backoff.
type rejectingMovieQueue struct {
	*fakeMovieQueueRepo
	rejected map[string]struct{}
	err      error
}

func (q *rejectingMovieQueue) RejectedContentIDsAwaitingBackoff(_ context.Context, _ []string) (map[string]struct{}, error) {
	return q.rejected, q.err
}

// A routine rescan leaves a movie the queue already rejected, with unchanged
// inputs, to the queue's backoff instead of asking the providers again. The
// item still counts as unmatched.
func TestRetryUnmatchedSkipsRejectedMoviesAwaitingBackoff(t *testing.T) {
	for _, tc := range []struct {
		name          string
		queue         *rejectingMovieQueue
		wantProcessed []string
		wantRetried   int
		wantUnmatched int
	}{
		{
			name:          "rejected movie is skipped",
			queue:         &rejectingMovieQueue{fakeMovieQueueRepo: &fakeMovieQueueRepo{}, rejected: map[string]struct{}{"movie-rejected": {}}},
			wantProcessed: []string{"movie-new"},
			wantRetried:   1,
			wantUnmatched: 2,
		},
		{
			name:          "failed queue read retries everything",
			queue:         &rejectingMovieQueue{fakeMovieQueueRepo: &fakeMovieQueueRepo{}, err: errors.New("queue unavailable")},
			wantProcessed: []string{"movie-rejected", "movie-new"},
			wantRetried:   2,
			wantUnmatched: 2,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newTestHarness()
			var processed []string
			h.service.hooks.process = func(_ context.Context, req ProcessRequest) (*ProcessResult, error) {
				processed = append(processed, req.ContentID)
				return &ProcessResult{Updated: false}, nil
			}
			for _, id := range []string{"movie-rejected", "movie-new"} {
				h.itemRepo.items[id] = &models.MediaItem{ContentID: id, Type: "movie", Status: "unmatched"}
			}
			h.itemRepo.unmatchedIDs = []string{"movie-rejected", "movie-new"}
			worker := NewMatchWorker(h.service, h.fileRepo, 1, 10, 0)
			worker.SetMovieFileClaimer(tc.queue)

			retried, stillUnmatched, err := worker.RetryUnmatchedItemsByFolderAndPathPrefix(context.Background(), 1, "/media/movies")
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(processed, tc.wantProcessed) {
				t.Errorf("processed %v, want %v", processed, tc.wantProcessed)
			}
			if retried != tc.wantRetried || stillUnmatched != tc.wantUnmatched {
				t.Errorf("retried/stillUnmatched = %d/%d, want %d/%d", retried, stillUnmatched, tc.wantRetried, tc.wantUnmatched)
			}
		})
	}
}

type flushingSeriesQueue struct {
	*fakeSeriesQueueRepo
	folderID int
	prefix   string
	calls    int
}

func (q *flushingSeriesQueue) FlushQuietWindow(_ context.Context, folderID int, pathPrefix string) (int, error) {
	q.calls++
	q.folderID, q.prefix = folderID, pathPrefix
	return 2, nil
}

func TestFlushTVQuietWindowForwardsToTheSeriesQueue(t *testing.T) {
	h := newTestHarness()
	queue := &flushingSeriesQueue{fakeSeriesQueueRepo: &fakeSeriesQueueRepo{}}
	worker := NewMatchWorker(h.service, h.fileRepo, 1, 10, 0)

	// Without the TV queue there is no quiet window to flush.
	worker.SetSeriesRootClaimer(queue, false)
	if err := worker.FlushTVQuietWindow(context.Background(), 7, "/media/tv"); err != nil || queue.calls != 0 {
		t.Fatalf("flush with the TV queue off: err=%v calls=%d, want no call", err, queue.calls)
	}

	worker.SetSeriesRootClaimer(queue, true)
	if err := worker.FlushTVQuietWindow(context.Background(), 7, "/media/tv"); err != nil {
		t.Fatal(err)
	}
	if queue.calls != 1 || queue.folderID != 7 || queue.prefix != "/media/tv" {
		t.Fatalf("flush forwarded folder=%d prefix=%q calls=%d, want 7 /media/tv 1", queue.folderID, queue.prefix, queue.calls)
	}
}
