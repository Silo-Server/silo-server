package scanner

import (
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Silo-Server/silo-server/internal/models"
)

// filmQueue records each batch of films and fails while broken is set.
type filmQueue struct {
	relinkQueue
	batches [][]int
	broken  atomic.Bool
}

func (q *filmQueue) EnqueueMovieFiles(ctx context.Context, fileIDs []int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if q.broken.Load() {
		return errors.New("database is down")
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	q.batches = append(q.batches, fileIDs)
	return nil
}

// The first film of a scan is queued at once, later ones together while the scan
// runs, and no film is lost when a batch fails or the scan is canceled.
func TestScanQueuesFilmsInBatches(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		queue := &filmQueue{}
		s := &Scanner{metadataQueue: queue}
		ctx, cancel := context.WithCancel(t.Context())
		folder := &models.MediaFolder{ID: 1, Type: "movies"}
		ctx, flush := s.batchMetadataQueues(ctx, folder, "/films")
		found := func(ids ...int) {
			t.Helper()
			for _, id := range ids {
				if err := s.enqueueNewFile(ctx, folder, &models.MediaFile{ID: id}); err != nil {
					t.Fatal(err)
				}
			}
			synctest.Wait()
		}
		want := func(when string, batches ...[]int) {
			t.Helper()
			queue.mu.Lock()
			defer queue.mu.Unlock()
			if !slices.EqualFunc(queue.batches, batches, slices.Equal) {
				t.Fatalf("%s: queued %v, want %v", when, queue.batches, batches)
			}
		}
		interval := func() {
			time.Sleep(movieQueueInterval) //nolint:forbidigo // the synctest clock, which moves at once.
			synctest.Wait()
		}

		found(1)
		want("one film", []int{1})
		found(2, 3)
		found(4)
		want("more films at once", []int{1})
		interval()
		want("after the interval", []int{1}, []int{2, 3, 4})

		interval()
		queue.broken.Store(true)
		found(5)
		interval()
		queue.broken.Store(false)
		found(6)
		want("after a failed batch", []int{1}, []int{2, 3, 4}, []int{5, 6})

		found(7, 8)
		cancel()
		if err := flush(); err != nil {
			t.Fatal(err)
		}
		want("after a canceled scan", []int{1}, []int{2, 3, 4}, []int{5, 6}, []int{7, 8})
	})
}
