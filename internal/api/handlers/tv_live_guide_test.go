package handlers

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// heldRefresher counts the refreshes running and holds each until it is
// let go.
type heldRefresher struct {
	running atomic.Int32
	release chan struct{}
}

func (r *heldRefresher) Refresh(ctx context.Context, _ string, _ bool) (livetv.PublishResult, error) {
	r.running.Add(1)
	defer r.running.Add(-1)
	select {
	case <-r.release:
	case <-ctx.Done():
	}
	return livetv.PublishResult{}, nil
}

// TestGuideRefreshesRunOneAtATime starts refreshes of three guide sources
// at once: while one runs the others wait, so one refresh's memory is the
// most the guide part holds, and each runs in its turn.
func TestGuideRefreshesRunOneAtATime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		refresher := &heldRefresher{release: make(chan struct{})}
		guide := &TVLiveGuide{Refresher: refresher}
		var (
			wg   sync.WaitGroup
			done atomic.Int32
		)
		for _, id := range []string{"a", "b", "c"} {
			work := guide.refreshWork(id, false)
			wg.Go(func() {
				if _, err := work(t.Context()); err != nil {
					t.Errorf("refresh %s: %v", id, err)
				}
				done.Add(1)
			})
		}
		for finished := int32(0); finished < 3; finished++ {
			synctest.Wait()
			if running := refresher.running.Load(); running != 1 || done.Load() != finished {
				t.Fatalf("%d refreshes running with %d finished; want one at a time", running, done.Load())
			}
			refresher.release <- struct{}{}
		}
		wg.Wait()
	})
}
