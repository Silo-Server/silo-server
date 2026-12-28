package livetvfake

import (
	"context"
	"slices"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// removalClock is a source's removal clock: the time it has been on and
// refreshing successfully, when it last moved (nil: stopped), the refresh
// interval in force since, which bounds the next gap, and how many
// refreshes failed since it last moved (Source.RemovalStalled).
type removalClock struct {
	count       time.Duration
	at          *time.Time
	interval    time.Duration
	interrupted int
}

// Bounds of one gap's count and how many refreshes must miss a channel,
// as sourcestore has them.
const (
	maxCountedGap = 24 * time.Hour
	seenToRemove  = 2
)

// gapBound is the most one gap counts under interval.
func gapBound(interval time.Duration) time.Duration {
	if interval > 0 {
		return min(2*interval, maxCountedGap)
	}
	return maxCountedGap
}

// stopClock stops a source's removal clock: the next successful refresh
// starts it again and removes nothing.
func (s *SourceStore) stopClock(sourceID string) {
	c := s.clocks[sourceID]
	c.at = nil
	s.clocks[sourceID] = c
}

// reckon sets what the removal window leaves the absent channels of a
// source (RemovalIn) and how many are due.
func (s *SourceStore) reckon(source *livetv.Source, channels []livetv.SourceChannel) {
	window, clock := time.Duration(source.RemoveUnlistedAfterDays)*24*time.Hour, s.clocks[source.ID].count
	for i := range channels {
		channels[i].RemovalIn = nil
		if channels[i].Present {
			continue
		}
		in := max(window-(clock-s.absentAt[channels[i].ID]), 0)
		channels[i].RemovalIn = &in
	}
	source.RemovalDue = s.dueAt(source.ID, channels, source.RemoveUnlistedAfterDays)
	source.RemovalStalled = source.Enabled && s.clocks[source.ID].interrupted >= livetv.RemovalStalledAfter &&
		slices.ContainsFunc(channels, func(c livetv.SourceChannel) bool { return !c.Present })
}

// dueAt counts the channels a window of days makes due, as sourcestore's
// RemovalDueAt: past the window and, above a window of 0, missed already
// by one refresh that moved the clock.
func (s *SourceStore) dueAt(sourceID string, channels []livetv.SourceChannel, days int) int {
	window, clock := time.Duration(days)*24*time.Hour, s.clocks[sourceID].count
	n := 0
	for _, c := range channels {
		if !c.Present && clock-s.absentAt[c.ID] >= window && (days == 0 || s.absentSeen[c.ID] >= seenToRemove-1) {
			n++
		}
	}
	return n
}

// RemovalDueAt counts the channels of a source a window of days makes due
// (livetv.SourceAdmin).
func (s *SourceStore) RemovalDueAt(_ context.Context, sourceID string, days int) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.sources[sourceID]; !ok {
		return 0, livetv.ErrNotFound
	}
	if days < 0 || days > livetv.MaxRemoveUnlistedAfterDays {
		return 0, &livetv.FieldError{Field: "remove_unlisted_after_days", Detail: outOfRange}
	}
	return s.dueAt(sourceID, s.channels[sourceID], days), nil
}
