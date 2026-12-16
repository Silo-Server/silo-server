package nodesessions

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/redis/go-redis/v9/maintnotifications"
)

// Overlapping requests for one playback session (a HEAD probe or a second
// range request while a GET plays) each hold the session. Only the last
// release may end it, in memory and in Redis.
func TestHoldKeepsSessionUntilLastOverlappingRequestEnds(t *testing.T) {
	redisStub := startRedisStub(t)
	tracker := redisStub.tracker(t)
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
	tracker.waitWrites(ctx)

	if got := tracker.ActiveCount(); got != 1 {
		t.Fatalf("ActiveCount after overlapping requests ended = %d, want 1", got)
	}
	if !redisStub.exists(tracker.redisKey(info.SessionID)) {
		t.Fatal("session record deleted from Redis while a request still holds it")
	}

	releasePlaying(ctx)
	tracker.waitWrites(ctx)
	if got := tracker.ActiveCount(); got != 0 {
		t.Fatalf("ActiveCount after last request ended = %d, want 0", got)
	}
	if redisStub.exists(tracker.redisKey(info.SessionID)) {
		t.Fatal("session record kept in Redis after its last request ended")
	}
}

// A direct-play stream arrives as a series of range requests with gaps
// between them. The last release of a lingering hold must keep the session
// counted and its record in Redis until sessionTTL passes with no new request.
func TestHoldLingeringKeepsSessionThroughGapBetweenRequests(t *testing.T) {
	redisStub := startRedisStub(t)
	tracker := redisStub.tracker(t)
	ctx := context.Background()
	info := SessionInfo{SessionID: "play-1", Type: "direct_play"}
	key := tracker.redisKey(info.SessionID)

	for range 2 {
		release := tracker.HoldLingering(ctx, info)
		release(ctx, true)
		if got := tracker.ActiveCount(); got != 1 {
			t.Fatalf("ActiveCount in the gap after a request = %d, want 1", got)
		}
		tracker.waitWrites(ctx)
		tracker.mu.Lock()
		tracker.touched[info.SessionID] = time.Now().Add(-sessionTTL / 2)
		tracker.mu.Unlock()
		tracker.refreshAll(ctx)
		tracker.waitWrites(ctx)
		if !redisStub.exists(key) {
			t.Fatal("session record deleted from Redis in the gap after a request")
		}
		// The record ends with the count: refresh must not give it a new TTL.
		if got := redisStub.ttl(key); got <= 0 || got > sessionTTL/2 {
			t.Fatalf("record TTL after refresh in the gap = %s, want the linger's remaining time, at most %s", got, sessionTTL/2)
		}
	}

	// A replan to HLS on the same proxy keeps the session ID. Its first Touch
	// must write its own record over the lingering one, as it does after a
	// plain Hold release.
	tracker.Touch(ctx, SessionInfo{SessionID: info.SessionID, Type: "transcode"})
	tracker.waitWrites(ctx)
	if got := redisStub.recordType(t, key); got != "transcode" {
		t.Fatalf("record type after Touch following a lingering release = %q, want %q", got, "transcode")
	}

	tracker.mu.Lock()
	tracker.touched[info.SessionID] = time.Now().Add(-sessionTTL - time.Second)
	tracker.mu.Unlock()
	tracker.refreshAll(ctx)
	if got := tracker.ActiveCount(); got != 0 {
		t.Fatalf("ActiveCount after sessionTTL with no request = %d, want 0", got)
	}
}

// Only a request that delivered media lingers. A HEAD probe, a refusal or an
// unsatisfiable range must not keep a node's capacity for sessionTTL, and one
// that arrives while an earlier request's linger runs must leave it as it was.
func TestHoldLingeringCountsOnlyDeliveredRequests(t *testing.T) {
	redisStub := startRedisStub(t)
	tracker := redisStub.tracker(t)
	ctx := context.Background()
	info := SessionInfo{SessionID: "play-1", Type: "direct_play"}
	key := tracker.redisKey(info.SessionID)

	tracker.HoldLingering(ctx, info)(ctx, false)
	tracker.waitWrites(ctx)
	if got := tracker.ActiveCount(); got != 0 || redisStub.exists(key) {
		t.Fatalf("after a request that delivered nothing: ActiveCount = %d, record exists = %t, want 0 and none", got, redisStub.exists(key))
	}

	tracker.HoldLingering(ctx, info)(ctx, true)
	tracker.mu.Lock()
	tracker.touched[info.SessionID] = time.Now().Add(-sessionTTL / 2)
	tracker.mu.Unlock()
	tracker.HoldLingering(ctx, info)(ctx, false)
	tracker.waitWrites(ctx)
	if got := tracker.ActiveCount(); got != 1 || !redisStub.exists(key) {
		t.Fatalf("after a request that delivered nothing during a linger: ActiveCount = %d, record exists = %t, want 1 and a record", got, redisStub.exists(key))
	}
	// Its hold gave the record a full TTL; the record goes back to the time the linger has left.
	if got := redisStub.ttl(key); got <= 0 || got > sessionTTL/2 {
		t.Fatalf("record TTL after it = %s, want the linger's remaining time, at most %s", got, sessionTTL/2)
	}

	// A range that delivered media can end while a probe for the same session
	// is still open. The probe ends last and must not take the linger with it.
	tracker.Remove(ctx, info.SessionID)
	get, probe := tracker.HoldLingering(ctx, info), tracker.HoldLingering(ctx, info)
	get(ctx, true)
	probe(ctx, false)
	tracker.waitWrites(ctx)
	if got := tracker.ActiveCount(); got != 1 || !redisStub.exists(key) {
		t.Fatalf("after a probe outlived a range that delivered media: ActiveCount = %d, record exists = %t, want 1 and a record", got, redisStub.exists(key))
	}

	// Remove ends a session outright. The lingering release writes its record
	// outside the lock, so a Remove that lands first must not be undone by it.
	tracker.Remove(ctx, info.SessionID)
	last := tracker.HoldLingering(ctx, info)
	tracker.waitWrites(ctx)
	redisStub.beforeNextSet(func() { tracker.Remove(ctx, info.SessionID) })
	last(ctx, true)
	tracker.waitWrites(ctx)
	if got := tracker.ActiveCount(); got != 0 || redisStub.exists(key) {
		t.Fatalf("after Remove raced a lingering release: ActiveCount = %d, record exists = %t, want 0 and none", got, redisStub.exists(key))
	}
	tracker.HoldLingering(ctx, info)(ctx, true)

	// A replan to remux on the same node keeps the session ID. When the remux
	// ends, the direct play's linger must not come back.
	tracker.Hold(ctx, SessionInfo{SessionID: info.SessionID, Type: "remux"})(ctx)
	tracker.waitWrites(ctx)
	if got := tracker.ActiveCount(); got != 0 || redisStub.exists(key) {
		t.Fatalf("after a remux that followed a lingering direct play ended: ActiveCount = %d, record exists = %t, want 0 and none", got, redisStub.exists(key))
	}

	// The remux can also start while a direct-play range is still open, and
	// end before it. That range's release is then the last, and must not make
	// the finished remux linger.
	straggler := tracker.HoldLingering(ctx, info)
	tracker.Hold(ctx, SessionInfo{SessionID: info.SessionID, Type: "remux"})(ctx)
	straggler(ctx, true)
	tracker.waitWrites(ctx)
	if got := tracker.ActiveCount(); got != 0 || redisStub.exists(key) {
		t.Fatalf("after a direct-play range outlived a remux on the same session: ActiveCount = %d, record exists = %t, want 0 and none", got, redisStub.exists(key))
	}

	// The other way round: a replan from remux to direct play, whose first
	// range starts while the remux request is still open. The session is a
	// direct play from then on and lingers after that range.
	remux := tracker.Hold(ctx, SessionInfo{SessionID: info.SessionID, Type: "remux"})
	first := tracker.HoldLingering(ctx, info)
	remux(ctx)
	first(ctx, true)
	tracker.waitWrites(ctx)
	if got := tracker.ActiveCount(); got != 1 || !redisStub.exists(key) {
		t.Fatalf("after a direct play's first range that started during a remux: ActiveCount = %d, record exists = %t, want 1 and a record", got, redisStub.exists(key))
	}
}

// An authoritative Remove ends the session; a hold taken before it must not
// end a hold taken after the session was registered again.
func TestHoldReleasedAfterRemoveLeavesNewHoldAlone(t *testing.T) {
	redisStub := startRedisStub(t)
	tracker := redisStub.tracker(t)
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

// A held session's Redis record can go missing while it plays: its SET can
// fail, or Redis can lose it. The refresh loop must write the record back while
// a hold remains, and must not bring back a session whose last hold has ended.
func TestRefreshRestoresHeldSessionRecord(t *testing.T) {
	redisStub := startRedisStub(t)
	tracker := redisStub.tracker(t)
	ctx := context.Background()
	info := SessionInfo{SessionID: "play-1", Type: "direct_play"}
	key := tracker.redisKey(info.SessionID)

	release := tracker.Hold(ctx, info)
	tracker.waitWrites(ctx)
	redisStub.drop(key)
	tracker.refreshAll(ctx)
	tracker.waitWrites(ctx)
	if !redisStub.exists(key) {
		t.Fatal("refresh left a held session without its Redis record")
	}

	release(ctx)
	tracker.refreshAll(ctx)
	tracker.waitWrites(ctx)
	if redisStub.exists(key) {
		t.Fatal("refresh brought back a session whose last hold had ended")
	}
}

// The last release can end a session after refresh has read its record but
// before refresh's write reaches Redis. That write must not leave the ended
// session in Redis for another TTL, or replace the record of a request that
// registered the session again. A lingering last release is the exception: it
// keeps the session counted and its record.
func TestRefreshDoesNotRestoreSessionReleasedMidRefresh(t *testing.T) {
	for _, tc := range []struct {
		name string
		// lingerRelease takes the hold with HoldLingering, as a direct-play
		// request does.
		lingerRelease bool
		// touchAfterRelease re-registers the session through Touch, as an
		// HLS replan on the same proxy does, before the refresh write lands.
		touchAfterRelease bool
		// holdAfterRelease starts a new request for the session, as a
		// remux replan on the same proxy does, before the refresh write lands.
		holdAfterRelease bool
		// wantType is the type of the record left in Redis, or "" for none.
		wantType string
		// wantCount is ActiveCount once the refresh finishes.
		wantCount int
	}{
		{name: "released"},
		{name: "released then touched", touchAfterRelease: true, wantType: "hls", wantCount: 1},
		{name: "released then held again", holdAfterRelease: true, wantType: "remux", wantCount: 1},
		{name: "released lingering", lingerRelease: true, wantType: "direct_play", wantCount: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			redisStub := startRedisStub(t)
			tracker := redisStub.tracker(t)
			ctx := context.Background()
			info := SessionInfo{SessionID: "play-1", Type: "direct_play"}
			key := tracker.redisKey(info.SessionID)

			var release func(context.Context)
			if tc.lingerRelease {
				lingering := tracker.HoldLingering(ctx, info)
				release = func(ctx context.Context) { lingering(ctx, true) }
			} else {
				release = tracker.Hold(ctx, info)
			}
			tracker.waitWrites(ctx)
			redisStub.beforeNextSet(func() {
				release(ctx)
				if tc.touchAfterRelease {
					tracker.Touch(ctx, SessionInfo{SessionID: info.SessionID, Type: "hls"})
				}
				if tc.holdAfterRelease {
					tracker.Hold(ctx, SessionInfo{SessionID: info.SessionID, Type: "remux"})
				}
			})
			tracker.refreshAll(ctx)
			tracker.waitWrites(ctx)
			if tc.touchAfterRelease {
				// The next HLS segment fetch.
				tracker.Touch(ctx, SessionInfo{SessionID: info.SessionID, Type: "hls"})
			}
			tracker.waitWrites(ctx)

			if got := redisStub.recordType(t, key); got != tc.wantType {
				t.Fatalf("record type after refresh = %q, want %q", got, tc.wantType)
			}
			if got := tracker.ActiveCount(); got != tc.wantCount {
				t.Fatalf("ActiveCount after refresh = %d, want %d", got, tc.wantCount)
			}
		})
	}
}

// A proxy far from Redis must not hold back a range request for a Redis round
// trip: Hold and its release change the session at once and leave the record
// write to the flusher, which sends a new session's record without waiting.
func TestHoldDoesNotWaitOnRedis(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		redis := newGatedRedis(t)
		tracker := NewTracker(redis.client, "http://proxy-a", "proxy-a", "proxy")
		ctx := t.Context()
		info := SessionInfo{SessionID: "play-1", Type: "direct_play"}

		var release func(context.Context, bool)
		returnsAtOnce(t, "HoldLingering", func() { release = tracker.HoldLingering(ctx, info) })
		if got := tracker.ActiveCount(); got != 1 {
			t.Fatalf("ActiveCount while Redis is stalled = %d, want 1", got)
		}
		if got := redis.sent(); !slices.Equal(got, []string{"set play-1"}) {
			t.Fatalf("writes sent after the first hold = %v, want its record", got)
		}
		returnsAtOnce(t, "the release", func() { release(ctx, true) })

		redis.open()
		tracker.waitWrites(ctx)
		if !redis.has(tracker.redisKey(info.SessionID)) {
			t.Fatal("lingering session has no record once Redis answers")
		}
	})
}

// While a write is in flight, later changes to the same session are kept as
// one queued write, the latest, and sent after it. A DEL must never be
// overtaken by the SET that was in flight before it, and a refresh while
// writes are queued adds no write of its own.
func TestRecordWritesCoalescePerSessionInOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		redis := newGatedRedis(t)
		tracker := NewTracker(redis.client, "http://proxy-a", "proxy-a", "proxy")
		ctx := t.Context()
		first := SessionInfo{SessionID: "play-1", Type: "direct_play"}

		var release func(context.Context, bool)
		returnsAtOnce(t, "HoldLingering", func() { release = tracker.HoldLingering(ctx, first) })
		for range 100 {
			release(ctx, true)
			release = tracker.HoldLingering(ctx, first)
		}
		release(ctx, true)
		tracker.Hold(ctx, SessionInfo{SessionID: "play-2", Type: "remux"})
		tracker.Touch(ctx, SessionInfo{SessionID: "play-3", Type: "transcode"})
		tracker.Remove(ctx, first.SessionID)
		tracker.refreshAll(ctx)
		synctest.Wait()
		if got := redis.sent(); len(got) != 1 {
			t.Fatalf("writes sent while the first was in flight = %v, want only the first", got)
		}

		redis.open()
		tracker.waitWrites(ctx)
		got := redis.sent()
		slices.Sort(got[1:])
		if want := []string{"set play-1", "del play-1", "set play-2", "set play-3"}; !slices.Equal(got, want) {
			t.Fatalf("writes sent = %v, want %v", got, want)
		}
		if redis.has(tracker.redisKey(first.SessionID)) || !redis.has(tracker.redisKey("play-2")) || !redis.has(tracker.redisKey("play-3")) {
			t.Fatal("Redis does not hold the records the tracker last decided on")
		}
	})
}

// A batch that times out can still reach Redis afterwards, on the connection
// the client gave up. The writes that follow it, or the write itself when it
// was lost, must still leave Redis with the record the tracker decided on.
func TestFailedBatchDoesNotOverwriteLaterWrites(t *testing.T) {
	for _, tc := range []struct {
		name string
		// lost drops the timed-out batch instead of applying it late.
		lost bool
		// after runs once the first write is in flight.
		after func(ctx context.Context, tracker *Tracker, release func(context.Context))
		// wantType is the type of the record left in Redis, or "" for none.
		wantType string
	}{
		{
			name:  "session ended",
			after: func(ctx context.Context, _ *Tracker, release func(context.Context)) { release(ctx) },
		},
		{
			name: "session touched again",
			after: func(ctx context.Context, tracker *Tracker, release func(context.Context)) {
				release(ctx)
				tracker.Touch(ctx, SessionInfo{SessionID: "play-1", Type: "hls"})
			},
			wantType: "hls",
		},
		{
			name:     "write lost",
			lost:     true,
			after:    func(context.Context, *Tracker, func(context.Context)) {},
			wantType: "remux",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				redis := newGatedRedis(t)
				redis.stallFirstOnly(tc.lost)
				tracker := NewTracker(redis.client, "http://proxy-a", "proxy-a", "proxy")
				ctx := t.Context()

				var release func(context.Context)
				returnsAtOnce(t, "Hold", func() { release = tracker.Hold(ctx, SessionInfo{SessionID: "play-1", Type: "remux"}) })
				tc.after(ctx, tracker, release)
				// The batch times out, and its write reaches Redis a little later.
				time.Sleep(recordWriteTimeout + time.Second) //nolint:forbidigo // synctest fake clock: lets the batch time out, then delivers its write late
				redis.open()
				synctest.Wait()
				tracker.waitWrites(ctx)

				if got := redis.recordType(t, tracker.redisKey("play-1")); got != tc.wantType {
					t.Fatalf("record type = %q, want %q", got, tc.wantType)
				}
			})
		})
	}
}

// A write from a timed-out batch can reach Redis even after the pause that
// follows it, and overwrite a later record. The next refresh must write the
// record of a session that only Touch keeps counted again, as it does for a
// held one, so the wrong record lasts at most one refresh interval.
func TestRefreshRewritesTouchedRecordAfterLateWrite(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		redis := newGatedRedis(t)
		redis.stallFirstOnly(false)
		tracker := NewTracker(redis.client, "http://proxy-a", "proxy-a", "proxy")
		ctx := t.Context()
		key := tracker.redisKey("play-1")

		var release func(context.Context)
		returnsAtOnce(t, "Hold", func() { release = tracker.Hold(ctx, SessionInfo{SessionID: "play-1", Type: "remux"}) })
		release(ctx)
		tracker.Touch(ctx, SessionInfo{SessionID: "play-1", Type: "hls"})
		// The batch times out, the Touch's record is written after the pause,
		// and only then does the timed-out write reach Redis.
		time.Sleep(recordWriteTimeout + failedBatchPause + time.Second) //nolint:forbidigo // synctest fake clock: lets the late write arrive after the pause
		redis.open()
		synctest.Wait()
		if got := redis.recordType(t, key); got != "remux" {
			t.Fatalf("record type after the late write = %q, want the late %q", got, "remux")
		}

		tracker.refreshAll(ctx)
		tracker.waitWrites(ctx)
		if got := redis.recordType(t, key); got != "hls" {
			t.Fatalf("record type after the next refresh = %q, want %q", got, "hls")
		}
	})
}

// A queued SET whose time ran out before it was sent must not write a record
// with no expiry or one that outlives its session; it is sent as a DEL.
func TestExpiredQueuedRecordIsDeleted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		redis := newGatedRedis(t)
		redis.open()
		tracker := NewTracker(redis.client, "http://proxy-a", "proxy-a", "proxy")
		tracker.store.writeSessions(map[string]recordWrite{
			"play-1": {record: []byte(`{"session_id":"play-1"}`), expires: time.Now().Add(-time.Millisecond)},
		})
		if got := redis.sent(); !slices.Equal(got, []string{"del play-1"}) {
			t.Fatalf("writes sent for an expired record = %v, want its DEL", got)
		}
	})
}

// Shutdown deletes the records of every session, including ones whose first
// write is still queued, and does not wait past its deadline on a stalled Redis.
func TestCleanupDeletesQueuedRecordsWithinItsDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		redis := newGatedRedis(t)
		redis.loseTimedOut()
		tracker := NewTracker(redis.client, "http://proxy-a", "proxy-a", "proxy")
		ctx := t.Context()
		returnsAtOnce(t, "Hold", func() { tracker.Hold(ctx, SessionInfo{SessionID: "play-1", Type: "remux"}) })
		tracker.Hold(ctx, SessionInfo{SessionID: "play-2", Type: "remux"})

		const deadline = 5 * time.Second
		cleanupCtx, cancel := context.WithTimeout(ctx, deadline)
		defer cancel()
		start := time.Now()
		tracker.Cleanup(cleanupCtx)
		if waited := time.Since(start); waited > deadline {
			t.Fatalf("Cleanup on a stalled Redis returned after %s, past its deadline %s", waited, deadline)
		}

		redis.open()
		tracker.waitWrites(ctx)
		if redis.has(tracker.redisKey("play-1")) || redis.has(tracker.redisKey("play-2")) {
			t.Fatal("a session record outlived Cleanup")
		}
	})
}

// Requests can go on while a proxy shuts down. Cleanup waits for its own
// deletes, not for a queue that their writes keep filling.
func TestCleanupDoesNotWaitForLaterWrites(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		redis := newGatedRedis(t)
		redis.open()
		redis.answerAfter(30 * time.Millisecond)
		tracker := NewTracker(redis.client, "http://proxy-a", "proxy-a", "proxy")
		ctx := t.Context()
		for i := range 3 {
			tracker.Hold(ctx, SessionInfo{SessionID: "old-" + strconv.Itoa(i), Type: "remux"})
		}
		tracker.waitWrites(ctx)

		stop := make(chan struct{})
		var traffic sync.WaitGroup
		traffic.Go(func() {
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				case <-time.After(10 * time.Millisecond):
				}
				tracker.HoldLingering(ctx, SessionInfo{SessionID: "late-" + strconv.Itoa(i%30), Type: "direct_play"})(ctx, true)
			}
		})
		cleanupCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		start := time.Now()
		tracker.Cleanup(cleanupCtx)
		waited := time.Since(start)
		close(stop)
		traffic.Wait()
		tracker.waitWrites(ctx)

		if waited >= time.Second {
			t.Fatalf("Cleanup waited %s under steady requests, want only for its own deletes", waited)
		}
		for i := range 3 {
			if redis.has(tracker.redisKey("old-" + strconv.Itoa(i))) {
				t.Fatal("a record Cleanup deleted is still in Redis")
			}
		}
	})
}

// returnsAtOnce runs fn and fails the test unless fn returns without waiting
// on Redis. It runs in a synctest bubble.
func returnsAtOnce(t *testing.T, what string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		fn()
		close(done)
	}()
	synctest.Wait()
	select {
	case <-done:
	default:
		t.Fatalf("%s waited on a stalled Redis", what)
	}
}

// gatedRedis is a Redis client that answers from memory, inside a synctest
// bubble. Until open is called it holds every command, as a stalled Redis
// would. A command whose context ends while it is held fails, and is applied
// when open is called, as a write sent on a connection the client gave up can
// still reach Redis, unless loseTimedOut was called. It records each write it
// is sent as "<command> <session id>".
type gatedRedis struct {
	client  *redis.Client
	stalled chan struct{}
	once    sync.Once

	mu        sync.Mutex
	opened    bool
	firstOnly bool
	lose      bool
	latency   time.Duration
	pipelines int
	writes    []string
	keys      map[string]string
}

func newGatedRedis(t *testing.T) *gatedRedis {
	t.Helper()
	g := &gatedRedis{stalled: make(chan struct{}), keys: make(map[string]string)}
	g.client = redis.NewClient(&redis.Options{
		Addr:            "127.0.0.1:0",
		DisableIdentity: true,
		// Its background loop would keep fake time moving in a synctest
		// bubble, so a test blocked on the gate would hang instead of failing.
		MaintNotificationsConfig: &maintnotifications.Config{Mode: maintnotifications.ModeDisabled},
	})
	g.client.AddHook(g)
	t.Cleanup(func() {
		g.open()
		_ = g.client.Close()
	})
	return g
}

// stallFirstOnly holds only the first command or pipeline; later ones are
// answered at once. lose drops it when it times out.
func (g *gatedRedis) stallFirstOnly(lose bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.firstOnly, g.lose = true, lose
}

// loseTimedOut drops a held command whose context ended instead of applying
// it later.
func (g *gatedRedis) loseTimedOut() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.lose = true
}

// answerAfter makes every command take d.
func (g *gatedRedis) answerAfter(d time.Duration) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.latency = d
}

// DialHook refuses to dial: every command is answered by the hooks below, and
// a real dial would leave the synctest bubble.
func (g *gatedRedis) DialHook(redis.DialHook) redis.DialHook {
	return func(context.Context, string, string) (net.Conn, error) {
		return nil, errors.New("gatedRedis does not dial")
	}
}

func (g *gatedRedis) ProcessHook(redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		return g.run(ctx, []redis.Cmder{cmd})
	}
}

func (g *gatedRedis) ProcessPipelineHook(redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return g.run
}

func (g *gatedRedis) run(ctx context.Context, cmds []redis.Cmder) error {
	g.mu.Lock()
	for _, cmd := range cmds {
		key, _ := cmd.Args()[1].(string)
		g.writes = append(g.writes, cmd.Name()+" "+key[strings.LastIndex(key, ":")+1:])
	}
	stall := !g.opened && (!g.firstOnly || g.pipelines == 0)
	g.pipelines++
	lose, latency := g.lose, g.latency
	g.mu.Unlock()
	time.Sleep(latency) //nolint:forbidigo // synctest fake clock: a Redis round trip
	if stall {
		select {
		case <-g.stalled:
		case <-ctx.Done():
			for _, cmd := range cmds {
				cmd.SetErr(ctx.Err())
			}
			if !lose {
				go func() {
					<-g.stalled
					g.apply(cmds)
				}()
			}
			return ctx.Err()
		}
	}
	g.apply(cmds)
	return nil
}

func (g *gatedRedis) apply(cmds []redis.Cmder) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, cmd := range cmds {
		args := cmd.Args()
		key, _ := args[1].(string)
		switch cmd.Name() {
		case "set":
			switch value := args[2].(type) {
			case []byte:
				g.keys[key] = string(value)
			case string:
				g.keys[key] = value
			}
		case "del":
			delete(g.keys, key)
		}
	}
}

// open answers every held command, and every later one, at once.
func (g *gatedRedis) open() {
	g.mu.Lock()
	g.opened = true
	g.mu.Unlock()
	g.once.Do(func() { close(g.stalled) })
}

func (g *gatedRedis) sent() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.writes)
}

func (g *gatedRedis) has(key string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	_, ok := g.keys[key]
	return ok
}

// recordType returns the Type of the session record stored at key, or "" when
// there is none.
func (g *gatedRedis) recordType(t *testing.T, key string) string {
	t.Helper()
	g.mu.Lock()
	data, ok := g.keys[key]
	g.mu.Unlock()
	if !ok {
		return ""
	}
	var info SessionInfo
	if err := json.Unmarshal([]byte(data), &info); err != nil {
		t.Fatalf("decode record %s: %v", key, err)
	}
	return info.Type
}

// redisStub answers every command with a success reply and tracks each key's
// value, applying SET and DEL when it replies. That is enough Redis for the
// tracker, which ignores replies beyond logging errors.
type redisStub struct {
	addr string
	mu   sync.Mutex
	keys map[string]string
	// ttls holds the expiry each SET gave its key.
	ttls map[string]time.Duration
	// onSet, when set, runs once before the next SET is applied.
	onSet func()
}

// beforeNextSet runs fn once, just before the stub applies the next SET.
func (s *redisStub) beforeNextSet(fn func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.onSet = fn
}

func startRedisStub(t *testing.T) *redisStub {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	stub := &redisStub{addr: ln.Addr().String(), keys: make(map[string]string), ttls: make(map[string]time.Duration)}
	var wg sync.WaitGroup
	t.Cleanup(func() {
		_ = ln.Close()
		wg.Wait()
	})
	wg.Go(func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			wg.Go(func() { stub.serve(conn) })
		}
	})
	return stub
}

// tracker returns a tracker on the stub that has sent its queued writes by the
// time the test ends.
func (s *redisStub) tracker(t *testing.T) *Tracker {
	t.Helper()
	tr := NewTracker(s.client(t), "http://proxy-a", "proxy-a", "proxy")
	t.Cleanup(func() { tr.waitWrites(context.Background()) })
	return tr
}

func (s *redisStub) client(t *testing.T) *redis.Client {
	t.Helper()
	rdb := redis.NewClient(&redis.Options{Addr: s.addr, DisableIdentity: true})
	t.Cleanup(func() { _ = rdb.Close() })
	return rdb
}

func (s *redisStub) serve(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	r := bufio.NewReader(conn)
	for {
		args, err := readRESPCommand(r)
		if err != nil {
			return
		}
		reply := "+OK\r\n"
		switch strings.ToUpper(args[0]) {
		case "HELLO":
			// Refusing HELLO makes the client fall back to RESP2.
			reply = "-ERR unknown command 'HELLO'\r\n"
		case "SET":
			s.mu.Lock()
			hook := s.onSet
			s.onSet = nil
			s.mu.Unlock()
			if hook != nil {
				hook()
			}
			s.mu.Lock()
			s.keys[args[1]] = args[2]
			if len(args) >= 5 {
				if n, err := strconv.Atoi(args[4]); err == nil {
					unit := time.Second
					if strings.EqualFold(args[3], "px") {
						unit = time.Millisecond
					}
					s.ttls[args[1]] = time.Duration(n) * unit
				}
			}
			s.mu.Unlock()
		case "DEL":
			s.mu.Lock()
			for _, key := range args[1:] {
				delete(s.keys, key)
			}
			s.mu.Unlock()
			reply = ":" + strconv.Itoa(len(args)-1) + "\r\n"
		}
		if _, err := io.WriteString(conn, reply); err != nil {
			return
		}
	}
}

// drop deletes a key behind the tracker's back.
func (s *redisStub) drop(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.keys, key)
}

// ttl returns the expiry the latest SET gave key.
func (s *redisStub) ttl(key string) time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ttls[key]
}

func (s *redisStub) exists(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.keys[key]
	return ok
}

// recordType returns the Type of the session record stored at key, or "" when
// there is none.
func (s *redisStub) recordType(t *testing.T, key string) string {
	t.Helper()
	s.mu.Lock()
	data, ok := s.keys[key]
	s.mu.Unlock()
	if !ok {
		return ""
	}
	var info SessionInfo
	if err := json.Unmarshal([]byte(data), &info); err != nil {
		t.Fatalf("decode record %s: %v", key, err)
	}
	return info.Type
}

func readRESPCommand(r *bufio.Reader) ([]string, error) {
	n, err := readRESPLength(r, '*')
	if err != nil {
		return nil, err
	}
	args := make([]string, n)
	for i := range args {
		size, err := readRESPLength(r, '$')
		if err != nil {
			return nil, err
		}
		buf := make([]byte, size+2)
		if _, err := io.ReadFull(r, buf); err != nil {
			return nil, err
		}
		args[i] = string(buf[:size])
	}
	return args, nil
}

func readRESPLength(r *bufio.Reader, prefix byte) (int, error) {
	line, err := r.ReadString('\n')
	if err != nil {
		return 0, err
	}
	line = strings.TrimRight(line, "\r\n")
	if len(line) == 0 || line[0] != prefix {
		return 0, io.ErrUnexpectedEOF
	}
	return strconv.Atoi(line[1:])
}
