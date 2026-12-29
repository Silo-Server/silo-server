package livetv

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// TestRefreshesPastTheSlotsWait starts more refreshes than run at once, twenty
// of sources and one of guides: the rest stay queued, one runs as a slot
// frees, and a runner that closes ends the waiting ones without starting them.
func TestRefreshesPastTheSlotsWait(t *testing.T) {
	for kind, slots := range map[JobKind]int{JobSourceRefresh: 20, JobGuideRefresh: 1} {
		t.Run(string(kind), func(t *testing.T) { checkRefreshesPastTheSlotsWait(t, kind, slots) })
	}
}

func checkRefreshesPastTheSlotsWait(t *testing.T, kind JobKind, slots int) {
	synctest.Test(t, func(t *testing.T) {
		jobs := NewMemoryJobs(t.Context())
		var started atomic.Int32
		release := make(chan struct{})
		var ids []string
		for i := range slots + 5 {
			ids = append(ids, jobs.Start(kind, fmt.Sprint(i), func(ctx context.Context) (JobOutcome, error) {
				started.Add(1)
				select {
				case <-release:
					return JobOutcome{}, nil
				case <-ctx.Done():
					return JobOutcome{}, ctx.Err()
				}
			}).ID)
		}
		check := func(when string, want map[JobState]int) {
			t.Helper()
			synctest.Wait()
			got := map[JobState]int{}
			for _, id := range ids {
				job, err := jobs.Get(id)
				if err != nil {
					t.Fatal(err)
				}
				got[job.State]++
			}
			if fmt.Sprint(got) != fmt.Sprint(want) {
				t.Fatalf("%s: %v; want %v", when, got, want)
			}
		}
		check("all started", map[JobState]int{JobRunning: slots, JobQueued: 5})
		release <- struct{}{}
		check("one finished", map[JobState]int{JobSucceeded: 1, JobRunning: slots, JobQueued: 4})
		if err := jobs.Close(t.Context()); err != nil {
			t.Fatal(err)
		}
		check("closed", map[JobState]int{JobSucceeded: 1, JobFailed: slots + 4})
		if n := started.Load(); int(n) != slots+1 {
			t.Errorf("%d refreshes started, want the %d that got a slot", n, slots+1)
		}
	})
}

// countedGuides is a guide part whose refreshes take as long as the test
// says, run by the server's own job runner.
type countedGuides struct {
	GuideAdmin
	jobs  *MemoryJobs
	takes map[string]time.Duration
	reads map[string]*atomic.Int32
}

func (g *countedGuides) GetGuideSource(_ context.Context, id string) (GuideSource, error) {
	return GuideSource{ID: id, Enabled: true}, nil
}

func (g *countedGuides) RefreshGuideSource(_ context.Context, id string) (Job, error) {
	return g.jobs.Start(JobGuideRefresh, id, func(context.Context) (JobOutcome, error) {
		g.reads[id].Add(1)
		time.Sleep(g.takes[id]) //nolint:forbidigo // synctest advances virtual time
		return JobOutcome{}, nil
	}), nil
}

// TestAWaitingGuideIsReadOnce asks twice for two guide sources while the
// first is being read: the one being read may have passed what the second
// request is for and is read again, and the one still waiting its turn has
// read nothing and is read once.
func TestAWaitingGuideIsReadOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		jobs := NewMemoryJobs(t.Context())
		guides := &countedGuides{jobs: jobs, takes: map[string]time.Duration{"reading": 20 * time.Minute, "waiting": time.Minute},
			reads: map[string]*atomic.Int32{"reading": {}, "waiting": {}}}
		requests := &GuideRequests{Admin: func() GuideAdmin { return guides }}
		for range 2 {
			for _, id := range []string{"reading", "waiting"} {
				if _, err := requests.Request(t.Context(), id); err != nil {
					t.Fatal(err)
				}
				synctest.Wait()
			}
			time.Sleep(GuideRequestFloor + time.Minute) //nolint:forbidigo // synctest advances virtual time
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
