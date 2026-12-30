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
// so they have a loop of their own that neither a count nor its rest holds up.
//
// The node that ran the scan calls LibraryChanged, so each scan is counted
// once however many API nodes there are, and the result lands in Postgres
// where every node reads it.
type SmartCountScheduler struct {
	refresh func(ctx context.Context, libraryIDs []int, counts bool)
	// delay folds a burst of scans, such as autoscan ingesting one file at a
	// time, into one refresh.
	delay time.Duration

	forMembers, forCounts changedLibraries
	// took is how long the last refresh that counted each library took.
	tookMu sync.Mutex
	took   map[int]time.Duration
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
		refresh:    refresh,
		delay:      delay,
		forMembers: changedLibraries{ids: map[int]struct{}{}, wake: make(chan struct{}, 1)},
		forCounts:  changedLibraries{ids: map[int]struct{}{}, wake: make(chan struct{}, 1)},
		took:       map[int]time.Duration{},
	}
}

// LibraryChanged marks a library whose titles changed. It never blocks, so it
// is safe to call from an event bus observer.
func (s *SmartCountScheduler) LibraryChanged(libraryID int) {
	if s == nil || libraryID <= 0 {
		return
	}
	s.forMembers.add(libraryID)
	s.forCounts.add(libraryID)
}

// Run refreshes the changed libraries' smart collections until ctx ends. A
// library that changes during a refresh is refreshed again afterwards.
func (s *SmartCountScheduler) Run(ctx context.Context) {
	var loops sync.WaitGroup
	loops.Go(func() { s.refreshMembers(ctx) })
	loops.Go(func() { s.refreshCounts(ctx) })
	loops.Wait()
}

// refreshMembers refreshes a changed library's members, and once more after
// repeatAfter. Refreshes that count are slow, so they also pick up titles edited
// in the seconds after a scan. While counting rests, the second refresh does, or
// a restricted profile could keep such a title until the rest ends.
func (s *SmartCountScheduler) refreshMembers(ctx context.Context) {
	again := map[int]time.Time{}
	for {
		var due <-chan time.Time
		if len(again) > 0 {
			due = time.After(time.Until(slices.MinFunc(slices.Collect(maps.Values(again)), time.Time.Compare)))
		}
		var libraryIDs []int
		select {
		case <-ctx.Done():
			return
		case <-due:
			for id, at := range again {
				if !at.After(time.Now()) {
					libraryIDs = append(libraryIDs, id)
					delete(again, id)
				}
			}
		case <-s.forMembers.wake:
			if !sleepContext(ctx, s.delay) {
				return
			}
			libraryIDs = s.forMembers.take()
			for _, id := range libraryIDs {
				again[id] = time.Now().Add(s.repeatAfter(id))
			}
		}
		if len(libraryIDs) > 0 && ctx.Err() == nil {
			s.refresh(ctx, libraryIDs, false)
		}
	}
}

// repeatAfter is twice the longest count known: a scan can end just after a
// count began, so counting without a rest would read the library's titles until
// that count and the next one end.
func (s *SmartCountScheduler) repeatAfter(libraryID int) time.Duration {
	s.tookMu.Lock()
	defer s.tookMu.Unlock()
	var longest time.Duration
	if _, counted := s.took[libraryID]; !counted {
		longest = time.Minute
	}
	for _, took := range s.took {
		longest = max(longest, took)
	}
	return 2 * longest
}

// refreshCounts counts everything that changed while counting rested in one
// refresh after the rest.
func (s *SmartCountScheduler) refreshCounts(ctx context.Context) {
	var restUntil time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.forCounts.wake:
		}
		if !sleepContext(ctx, max(s.delay, time.Until(restUntil))) {
			return
		}
		libraryIDs := s.forCounts.take()
		if len(libraryIDs) == 0 {
			continue
		}
		started := time.Now()
		s.refresh(ctx, libraryIDs, true)
		took := time.Since(started)
		s.tookMu.Lock()
		for _, id := range libraryIDs {
			s.took[id] = took
		}
		s.tookMu.Unlock()
		restUntil = time.Now().Add(min(smartCountRest*took, smartCountMaxRest))
	}
}

// changedLibraries holds the libraries that changed since the last take.
type changedLibraries struct {
	mu   sync.Mutex
	ids  map[int]struct{}
	wake chan struct{}
}

func (c *changedLibraries) add(id int) {
	c.mu.Lock()
	c.ids[id] = struct{}{}
	c.mu.Unlock()
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

func (c *changedLibraries) take() []int {
	c.mu.Lock()
	defer c.mu.Unlock()
	ids := slices.Collect(maps.Keys(c.ids))
	clear(c.ids)
	return ids
}

// sleepContext waits for d and reports whether ctx is still live.
func sleepContext(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return ctx.Err() == nil
	}
}
