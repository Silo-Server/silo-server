package livetv

import (
	"context"
	"testing"
	"time"
)

// keepAdmin answers GetGuideSource with a source turned on and counts the
// refreshes asked for.
type keepAdmin struct {
	GuideAdmin
	asked int
}

func (a *keepAdmin) GetGuideSource(context.Context, string) (GuideSource, error) {
	return GuideSource{Enabled: true}, nil
}

func (a *keepAdmin) RefreshGuideSource(context.Context, string) (Job, error) {
	a.asked++
	return Job{State: JobQueued}, nil
}

// TestAKeptRequestTakesTheEarlierDeadline pins that a request kept for
// sooner than one already kept is made at the sooner time, and the later
// timer then asks nothing more.
func TestAKeptRequestTakesTheEarlierDeadline(t *testing.T) {
	admin := &keepAdmin{}
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	var waits []time.Duration
	var timers []func()
	g := &GuideRequests{Admin: func() GuideAdmin { return admin }, Now: func() time.Time { return now },
		After: func(d time.Duration, f func()) { waits, timers = append(waits, d), append(timers, f) }}
	g.mu.Lock()
	g.keepLocked("g", GuideRequestFloor)
	g.keepLocked("g", GuideTrailingWait)
	g.mu.Unlock()
	if len(timers) != 2 || waits[1] != GuideTrailingWait {
		t.Fatalf("timers %v; want the sooner one set too", waits)
	}
	now = now.Add(GuideTrailingWait)
	timers[1]()
	if admin.asked != 1 {
		t.Fatalf("%d refreshes when the sooner time came; want one", admin.asked)
	}
	now = now.Add(GuideRequestFloor)
	timers[0]()
	if admin.asked != 1 {
		t.Errorf("%d refreshes after the later timer; want it to ask nothing more", admin.asked)
	}
}
