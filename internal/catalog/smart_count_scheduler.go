package catalog

import (
	"context"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"time"
)

// After a refresh with counts, SmartCountScheduler counts nothing for
// smartCountRest times as long as that took, at most smartCountMaxRest.
// Counting reads every title of a collection again: with 200,000 films and 50
// collections it takes seconds, and autoscan can ask for it after every new
// file.
const (
	smartCountRest    = 10
	smartCountMaxRest = 15 * time.Minute
)

// SmartCountScheduler refreshes the smart collections that draw from a library
// soon after a scan changes that library's titles. Unrestricted viewers read
// the stored count, so without it they would see the old number until the
// hourly refresh. The stored members decide what restricted profiles may see,
// so they are refreshed after every scan, also while counting rests.
//
// The node that ran the scan calls LibraryChanged, so each scan is counted
// once however many API nodes there are, and the result lands in Postgres
// where every node reads it.
type SmartCountScheduler struct {
	refresh func(ctx context.Context, libraryIDs []int, counts bool)
	// delay folds a burst of scans, such as autoscan ingesting one file at a
	// time, into one refresh.
	delay time.Duration

	mu      sync.Mutex
	pending map[int]struct{}
	wake    chan struct{}
}

// NewSmartCountScheduler returns a scheduler that refreshes through refresher
// once delay has passed since the first library changed.
func NewSmartCountScheduler(refresher *SmartCountRefresher, delay time.Duration) *SmartCountScheduler {
	return newSmartCountScheduler(func(ctx context.Context, libraryIDs []int, counts bool) {
		refreshed, errs := refresher.RefreshLibraries(ctx, libraryIDs, counts)
		slog.DebugContext(ctx, "smart-count refresh after library change complete", "component", "catalog",
			"library_ids", libraryIDs, "counts", counts, "refreshed", refreshed, "errors", errs)
	}, delay)
}

func newSmartCountScheduler(refresh func(context.Context, []int, bool), delay time.Duration) *SmartCountScheduler {
	return &SmartCountScheduler{
		refresh: refresh,
		delay:   delay,
		pending: map[int]struct{}{},
		wake:    make(chan struct{}, 1),
	}
}

// LibraryChanged marks a library whose titles changed. It never blocks, so it
// is safe to call from an event bus observer.
func (s *SmartCountScheduler) LibraryChanged(libraryID int) {
	if s == nil || libraryID <= 0 {
		return
	}
	s.mu.Lock()
	s.pending[libraryID] = struct{}{}
	s.mu.Unlock()
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// Run refreshes the changed libraries' smart collections until ctx ends, within
// delay of the first change. A library that changes during a refresh is
// refreshed again afterwards, and one that changes while counting rests is
// counted by the first refresh after the rest.
func (s *SmartCountScheduler) Run(ctx context.Context) {
	uncounted := map[int]struct{}{}
	var restUntil time.Time
	for ctx.Err() == nil {
		var rested <-chan time.Time
		if len(uncounted) > 0 {
			rested = time.After(time.Until(restUntil))
		}
		select {
		case <-ctx.Done():
			return
		case <-rested:
		case <-s.wake:
			select {
			case <-ctx.Done():
				return
			case <-time.After(s.delay):
			}
		}
		s.mu.Lock()
		changed := slices.Collect(maps.Keys(s.pending))
		clear(s.pending)
		s.mu.Unlock()
		for _, id := range changed {
			uncounted[id] = struct{}{}
		}
		if time.Now().Before(restUntil) {
			if len(changed) > 0 {
				s.refresh(ctx, changed, false)
			}
			continue
		}
		if len(uncounted) == 0 {
			continue
		}
		started := time.Now()
		s.refresh(ctx, slices.Collect(maps.Keys(uncounted)), true)
		clear(uncounted)
		restUntil = time.Now().Add(min(smartCountRest*time.Since(started), smartCountMaxRest))
	}
}
