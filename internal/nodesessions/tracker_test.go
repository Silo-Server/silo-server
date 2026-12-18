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

// Only a request that delivered media lingers. A HEAD probe, a refusal or an
// unsatisfiable range must not keep a node's capacity for sessionTTL, and one
// that arrives while an earlier request's linger runs must leave it as it was.
func TestHoldLingeringCountsOnlyDeliveredRequests(t *testing.T) {
	tracker := newTestTracker()
	ctx := context.Background()
	info := SessionInfo{SessionID: "play-1", Type: "direct_play"}
	check := func(when string, want int) {
		t.Helper()
		if got := tracker.ActiveCount(); got != want || listed(tracker, info.SessionID) != (want == 1) {
			t.Fatalf("%s: ActiveCount = %d, reported = %t, want %d", when, got, listed(tracker, info.SessionID), want)
		}
	}

	tracker.HoldLingering(ctx, info)(ctx, false)
	check("after a request that delivered nothing", 0)

	tracker.HoldLingering(ctx, info)(ctx, true)
	idleFor(tracker, info.SessionID, sessionTTL/2)
	tracker.HoldLingering(ctx, info)(ctx, false)
	check("after a request that delivered nothing during a linger", 1)
	// It did not start the linger again: the session leaves the count when
	// the first request's linger ends.
	idleFor(tracker, info.SessionID, sessionTTL+time.Second)
	check("once that linger ended", 0)

	// A range that delivered media can end while a probe for the same session
	// is still open. The probe ends last and must not take the linger with it.
	tracker.Remove(ctx, info.SessionID)
	get, probe := tracker.HoldLingering(ctx, info), tracker.HoldLingering(ctx, info)
	get(ctx, true)
	probe(ctx, false)
	check("after a probe outlived a range that delivered media", 1)

	// Remove ends a session outright, and a lingering release that lands
	// after it must not bring the session back.
	last := tracker.HoldLingering(ctx, info)
	tracker.Remove(ctx, info.SessionID)
	last(ctx, true)
	check("after Remove came before a lingering release", 0)
	tracker.HoldLingering(ctx, info)(ctx, true)

	// A replan to remux on the same node keeps the session ID. When the remux
	// ends, the direct play's linger must not come back.
	tracker.Hold(ctx, SessionInfo{SessionID: info.SessionID, Type: "remux"})(ctx)
	check("after a remux that followed a lingering direct play ended", 0)

	// The remux can also start while a direct-play range is still open, and
	// end before it. That range's release is then the last, and must not make
	// the finished remux linger.
	straggler := tracker.HoldLingering(ctx, info)
	tracker.Hold(ctx, SessionInfo{SessionID: info.SessionID, Type: "remux"})(ctx)
	straggler(ctx, true)
	check("after a direct-play range outlived a remux on the same session", 0)

	// The other way round: a replan from remux to direct play, whose first
	// range starts while the remux request is still open. The session is a
	// direct play from then on and lingers after that range.
	remux := tracker.Hold(ctx, SessionInfo{SessionID: info.SessionID, Type: "remux"})
	first := tracker.HoldLingering(ctx, info)
	remux(ctx)
	first(ctx, true)
	check("after a direct play's first range that started during a remux", 1)
}

// An authoritative Remove ends the session; a hold taken before it must not
// end a hold taken after the session was registered again.
func TestHoldReleasedAfterRemoveLeavesNewHoldAlone(t *testing.T) {
	tracker := newTestTracker()
	ctx := context.Background()
	info := SessionInfo{SessionID: "play-1", Type: "remux"}

	releaseStale := tracker.Hold(ctx, info)
	tracker.Remove(ctx, info.SessionID)
	releaseCurrent := tracker.Hold(ctx, info)
	releaseStale(ctx)

	if got := tracker.ActiveCount(); got != 1 {
		t.Fatalf("ActiveCount after stale release = %d, want 1", got)
	}
	releaseCurrent(ctx)
	if got := tracker.ActiveCount(); got != 0 {
		t.Fatalf("ActiveCount after current release = %d, want 0", got)
	}
}

// Cleanup, at shutdown, ends every session, so the node's last report lists
// none.
func TestCleanupEndsEverySession(t *testing.T) {
	tracker := newTestTracker()
	ctx := context.Background()
	tracker.Hold(ctx, SessionInfo{SessionID: "held", Type: "remux"})
	tracker.HoldLingering(ctx, SessionInfo{SessionID: "lingering", Type: "direct_play"})(ctx, true)
	tracker.Touch(ctx, SessionInfo{SessionID: "touched", Type: "transcode"})
	if got := tracker.ActiveCount(); got != 3 {
		t.Fatalf("ActiveCount = %d, want 3", got)
	}
	tracker.Cleanup(ctx)
	if report := tracker.ReportSnapshot(); tracker.ActiveCount() != 0 || len(report.Sessions) != 0 || len(report.Deliveries) != 0 {
		t.Fatalf("after Cleanup: ActiveCount = %d, report = %+v", tracker.ActiveCount(), report)
	}
}
