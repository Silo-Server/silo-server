package catalog

import (
	"context"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

type smartRefresh struct {
	at      time.Time
	library []int
	counts  bool
}

// changedLibrary is the library the numbered change is in: a second one changes
// once, soon after the first count, and the first one all the other times.
func changedLibrary(change int) int {
	if change == 5 {
		return 2
	}
	return 1
}

// runSmartCounts changes a library every five seconds for changes times, and
// returns the refreshes until all is quiet again. A refresh with counts takes
// cost, one without a second.
func runSmartCounts(t *testing.T, cost time.Duration, changes int) (begin time.Time, refreshes []smartRefresh) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		var mu sync.Mutex
		s := newSmartCountScheduler(func(_ context.Context, libraryIDs []int, counts bool) {
			mu.Lock()
			refreshes = append(refreshes, smartRefresh{time.Now(), slices.Clone(libraryIDs), counts})
			mu.Unlock()
			if counts {
				time.Sleep(cost) //nolint:forbidigo // fake time in a synctest bubble
			} else {
				time.Sleep(time.Second) //nolint:forbidigo // fake time in a synctest bubble
			}
		}, 10*time.Second)
		ctx, cancel := context.WithCancel(t.Context())
		stopped := make(chan struct{})
		go func() {
			defer close(stopped)
			s.Run(ctx)
		}()
		begin = time.Now()
		for i := range changes {
			s.LibraryChanged(changedLibrary(i))
			time.Sleep(5 * time.Second) //nolint:forbidigo // fake time in a synctest bubble
		}
		time.Sleep(time.Hour) //nolint:forbidigo // fake time in a synctest bubble
		cancel()
		<-stopped
	})
	return begin, refreshes
}

// Autoscan can change a library every few seconds, and counting a large
// server's smart collections takes seconds. Counting must leave the database
// time for everything else, and still count every change. The stored members
// decide what restricted profiles may see, so they can't wait for that.
func TestSmartCountsRestWhileMembersFollowEveryScan(t *testing.T) {
	const cost, changes = 8 * time.Second, 60
	begin, refreshes := runSmartCounts(t, cost, changes)

	var counting time.Duration
	for _, r := range refreshes {
		if r.counts && r.at.Before(begin.Add(changes*5*time.Second)) {
			counting += cost
		}
	}
	if counting > 40*time.Second {
		t.Errorf("counting took %v of five minutes of scans, want at most 40s", counting)
	}
	// covered returns how long after a change its library was refreshed.
	covered := func(library int, change time.Time, counts bool) time.Duration {
		for _, r := range refreshes {
			if !r.at.Before(change) && slices.Contains(r.library, library) && (r.counts || !counts) {
				return r.at.Sub(change)
			}
		}
		return time.Hour
	}
	for i := range changes {
		library, change := changedLibrary(i), begin.Add(time.Duration(i)*5*time.Second)
		// A change can come during a refresh, which ends first.
		if waited := covered(library, change, false); waited > cost+10*time.Second {
			t.Errorf("change %d: members of library %d refreshed after %v, want at most %v", i, library, waited, cost+10*time.Second)
		}
		if waited := covered(library, change, true); waited > smartCountRest*cost+20*time.Second {
			t.Errorf("change %d: library %d counted after %v, want at most %v", i, library, waited, smartCountRest*cost+20*time.Second)
		}
	}
}

// A refresh that times out on every collection must not stop counting for
// hours.
func TestSmartCountRestHasACeiling(t *testing.T) {
	const cost = 10 * time.Minute
	_, refreshes := runSmartCounts(t, cost, 180)
	refreshes = slices.DeleteFunc(refreshes, func(r smartRefresh) bool { return !r.counts })
	if len(refreshes) < 2 {
		t.Fatalf("counted %d times, want the changes during the first count to be counted too", len(refreshes))
	}
	if rested := refreshes[1].at.Sub(refreshes[0].at) - cost; rested > smartCountMaxRest+10*time.Second {
		t.Errorf("counting rested for %v, want at most %v", rested, smartCountMaxRest)
	}
}
