package worker

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Silo-Server/silo-server/internal/models"
)

// backlogRefresher always has another full batch of people due.
type backlogRefresher struct {
	claims     atomic.Int64
	lastLookup atomic.Int64
}

func (r *backlogRefresher) ClaimCandidates(_ context.Context, limit int) ([]int64, error) {
	batch := r.claims.Add(1)
	ids := make([]int64, limit)
	for i := range ids {
		ids[i] = batch*1000 + int64(i)
	}
	return ids, nil
}

func (r *backlogRefresher) RefreshPersonUnlessStartedSince(_ context.Context, id int64, _ time.Time) (*models.Person, error) {
	r.lastLookup.Store(id)
	return nil, nil
}

// Matching titles and looking up their people share the providers' request
// limits. While the server matches, a tick runs one batch, so a long scan can't
// stop lookups for good, and opening a person's page looks up only that person.
func TestPersonRefreshRunsOneBatchPerTickWhileMatching(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var matching atomic.Bool
		matching.Store(true)
		service := &backlogRefresher{}
		w := NewPersonRefreshWorker(service, PersonRefreshWorkerConfig{
			Interval: 10 * time.Minute, Delay: 500 * time.Millisecond, BatchSize: 100, Matching: matching.Load,
		})
		w.Start()
		defer w.Stop()

		time.Sleep(25 * time.Minute) //nolint:forbidigo // fake time in a synctest bubble
		if got := service.claims.Load(); got != 2 {
			t.Fatalf("claimed %d batches in two ticks while matching, want 2", got)
		}

		w.Enqueue(7, nil)
		synctest.Wait()
		if claims, looked := service.claims.Load(), service.lastLookup.Load(); claims != 2 || looked != 7 {
			t.Fatalf("after a page view: %d batches claimed and person %d looked up last, want 2 and 7", claims, looked)
		}

		matching.Store(false)
		time.Sleep(10 * time.Minute) //nolint:forbidigo // fake time in a synctest bubble
		// The tick at 30 minutes leaves 5 minutes for batches of 50 seconds.
		if got := service.claims.Load(); got < 7 {
			t.Fatalf("claimed %d batches after matching ended, want them back to back again", got)
		}
	})
}
