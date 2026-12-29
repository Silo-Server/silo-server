package handlers

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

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
		jobs := livetv.NewMemoryJobs(t.Context())
		var done atomic.Int32
		for _, id := range []string{"a", "b", "c"} {
			work := guide.refreshWork(id, false)
			jobs.Start(livetv.JobGuideRefresh, id, func(ctx context.Context) (livetv.JobOutcome, error) {
				defer done.Add(1)
				return work(ctx)
			})
		}
		for finished := int32(0); finished < 3; finished++ {
			synctest.Wait()
			if running := refresher.running.Load(); running != 1 || done.Load() != finished {
				t.Fatalf("%d refreshes running with %d finished; want one at a time", running, done.Load())
			}
			refresher.release <- struct{}{}
		}
		if err := jobs.Close(t.Context()); err != nil {
			t.Fatal(err)
		}
	})
}

// countedGuides is a guide part whose refreshes take as long as the test
// says, run by the server's own job runner.
type countedGuides struct {
	livetv.GuideAdmin
	jobs  *livetv.MemoryJobs
	takes map[string]time.Duration
	reads map[string]*atomic.Int32
}

func (g *countedGuides) GetGuideSource(_ context.Context, id string) (livetv.GuideSource, error) {
	return livetv.GuideSource{ID: id, Enabled: true}, nil
}

func (g *countedGuides) RefreshGuideSource(_ context.Context, id string) (livetv.Job, error) {
	return g.jobs.Start(livetv.JobGuideRefresh, id, func(context.Context) (livetv.JobOutcome, error) {
		g.reads[id].Add(1)
		time.Sleep(g.takes[id]) //nolint:forbidigo // synctest advances virtual time
		return livetv.JobOutcome{}, nil
	}), nil
}

// TestAWaitingGuideIsReadOnce asks twice for two guide sources while the
// first is being read: the one being read may have passed what the second
// request is for and is read again, and the one still waiting its turn has
// read nothing and is read once.
func TestAWaitingGuideIsReadOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		jobs := livetv.NewMemoryJobs(t.Context())
		guides := &countedGuides{jobs: jobs, takes: map[string]time.Duration{"reading": 20 * time.Minute, "waiting": time.Minute},
			reads: map[string]*atomic.Int32{"reading": {}, "waiting": {}}}
		requests := &livetv.GuideRequests{Admin: func() livetv.GuideAdmin { return guides }}
		for range 2 {
			for _, id := range []string{"reading", "waiting"} {
				if _, err := requests.Request(t.Context(), id); err != nil {
					t.Fatal(err)
				}
				synctest.Wait()
			}
			time.Sleep(livetv.GuideRequestFloor + time.Minute) //nolint:forbidigo // synctest advances virtual time
		}
		time.Sleep(2 * time.Hour) //nolint:forbidigo // synctest advances virtual time
		if reading, waiting := guides.reads["reading"].Load(), guides.reads["waiting"].Load(); reading != 2 || waiting != 1 {
			t.Errorf("the guide being read was read %d times and the waiting one %d; want 2 and 1", reading, waiting)
		}
		if err := jobs.Close(t.Context()); err != nil {
			t.Fatal(err)
		}
	})
}
