package nodesessions

import (
	"context"
	"sync"
	"testing"
	"time"
)

func newTestTracker() *Tracker {
	return NewReportingTracker("http://proxy-a", "proxy-a", "proxy")
}

// listedType is the type of the record the tracker reports for sessionID,
// and false when it reports none.
func listedType(tr *Tracker, sessionID string) (string, bool) {
	for _, info := range tr.ReportSnapshot().Sessions {
		if info.SessionID == sessionID {
			return info.Type, true
		}
	}
	return "", false
}

func listed(tr *Tracker, sessionID string) bool {
	_, ok := listedType(tr, sessionID)
	return ok
}

// idleFor sets how long ago the tracker last served a session it keeps by
// Touch or a linger.
func idleFor(tr *Tracker, sessionID string, d time.Duration) {
	tr.mu.Lock()
	tr.touched[sessionID] = time.Now().Add(-d)
	tr.mu.Unlock()
}

// Overlapping requests for one playback session (a HEAD probe or a second
// range request while a GET plays) each hold the session. Only the last
// release may end it, in the count and in the reports.
func TestHoldKeepsSessionUntilLastOverlappingRequestEnds(t *testing.T) {
	tracker := newTestTracker()
	ctx := context.Background()
	info := SessionInfo{SessionID: "play-1", Type: "remux"}

	releasePlaying := tracker.Hold(ctx, info)
	const overlapping = 8
	releases := make(chan func(context.Context), overlapping)
	var wg sync.WaitGroup
	for range overlapping {
		wg.Go(func() { releases <- tracker.Hold(ctx, info) })
	}
	wg.Wait()
	close(releases)
	for release := range releases {
		wg.Go(func() {
			release(ctx)
			release(ctx) // a repeated release must not end another request's hold
		})
	}
	wg.Wait()

	if got := tracker.ActiveCount(); got != 1 {
		t.Fatalf("ActiveCount after overlapping requests ended = %d, want 1", got)
	}
	if !listed(tracker, info.SessionID) {
		t.Fatal("session no longer reported while a request still holds it")
	}

	releasePlaying(ctx)
	if got := tracker.ActiveCount(); got != 0 {
		t.Fatalf("ActiveCount after last request ended = %d, want 0", got)
	}
	if listed(tracker, info.SessionID) {
		t.Fatal("session still reported after its last request ended")
	}
}

// A direct-play stream arrives as a series of range requests with gaps
// between them. The last release of a lingering hold must keep the session
// counted and reported until sessionTTL passes with no new request.
func TestHoldLingeringKeepsSessionThroughGapBetweenRequests(t *testing.T) {
	tracker := newTestTracker()
	ctx := context.Background()
	info := SessionInfo{SessionID: "play-1", Type: "direct_play"}

	for range 2 {
		release := tracker.HoldLingering(ctx, info)
		release(ctx, true)
		if got := tracker.ActiveCount(); got != 1 {
			t.Fatalf("ActiveCount in the gap after a request = %d, want 1", got)
		}
		idleFor(tracker, info.SessionID, sessionTTL/2)
		tracker.refreshAll(ctx)
		if got, ok := listedType(tracker, info.SessionID); !ok || got != "direct_play" {
			t.Fatalf("report in the gap after a request = %q, %v; want the direct play", got, ok)
		}
	}

	// A replan to HLS on the same proxy keeps the session ID. Its first Touch
	// must put its own record in place of the lingering one, as it does after
	// a plain Hold release.
	tracker.Touch(ctx, SessionInfo{SessionID: info.SessionID, Type: "transcode"})
	if got, _ := listedType(tracker, info.SessionID); got != "transcode" {
		t.Fatalf("record type after Touch following a lingering release = %q, want %q", got, "transcode")
	}

	idleFor(tracker, info.SessionID, sessionTTL+time.Second)
	tracker.refreshAll(ctx)
	if got := tracker.ActiveCount(); got != 0 || listed(tracker, info.SessionID) {
		t.Fatalf("after sessionTTL with no request: ActiveCount = %d, reported = %t; want 0 and not reported", got, listed(tracker, info.SessionID))
	}
}
