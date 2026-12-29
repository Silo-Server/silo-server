package livetv

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"testing/synctest"
)

// TestSourceRefreshesPastTheSlotsWait starts more source refreshes than run
// at once: the rest stay queued, one runs as a slot frees, and a runner that
// closes ends the waiting ones without starting them.
func TestSourceRefreshesPastTheSlotsWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		jobs := NewMemoryJobs(t.Context())
		var started atomic.Int32
		release := make(chan struct{})
		var ids []string
		for i := range 25 {
			ids = append(ids, jobs.StartSource(SourceRef{ID: fmt.Sprint(i)}, false, func(ctx context.Context) (JobOutcome, error) {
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
		check("25 started", map[JobState]int{JobRunning: 20, JobQueued: 5})
		release <- struct{}{}
		check("one finished", map[JobState]int{JobSucceeded: 1, JobRunning: 20, JobQueued: 4})
		if err := jobs.Close(t.Context()); err != nil {
			t.Fatal(err)
		}
		check("closed", map[JobState]int{JobSucceeded: 1, JobFailed: 24})
		if n := started.Load(); n != 21 {
			t.Errorf("%d refreshes started, want the 21 that got a slot", n)
		}
	})
}
