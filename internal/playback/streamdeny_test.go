package playback

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/redis/go-redis/v9"
)

// fakeStreamDenyClient stands in for the go-redis client: a key map with the
// TTL each SET carried, an injectable error, and call counts so tests can see
// when the cache short-circuits Redis.
type fakeStreamDenyClient struct {
	mu   sync.Mutex
	keys map[string]fakeStreamDenyKey
	err  error
	// stall holds each Set for this long, or until its context ends, like a
	// Redis that accepts a command and does not answer it.
	stall time.Duration
	// readStall is stall for each Get and MGet.
	readStall time.Duration
	gets      int
	sets      int
	mgets     int
}

type fakeStreamDenyKey struct {
	value string
	ttl   time.Duration
}

func newFakeStreamDenyClient() *fakeStreamDenyClient {
	return &fakeStreamDenyClient{keys: make(map[string]fakeStreamDenyKey)}
}

func holdReply(ctx context.Context, stall time.Duration) {
	if stall <= 0 {
		return
	}
	select {
	case <-ctx.Done():
	case <-time.After(stall):
	}
}

func (f *fakeStreamDenyClient) Set(ctx context.Context, key string, value any, expiration time.Duration) *redis.StatusCmd {
	cmd := redis.NewStatusCmd(ctx)
	holdReply(ctx, f.stall)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sets++
	if err := ctx.Err(); err != nil {
		cmd.SetErr(err)
		return cmd
	}
	if f.err != nil {
		cmd.SetErr(f.err)
		return cmd
	}
	f.keys[key] = fakeStreamDenyKey{value: fmt.Sprint(value), ttl: expiration}
	cmd.SetVal("OK")
	return cmd
}

func (f *fakeStreamDenyClient) Get(ctx context.Context, key string) *redis.StringCmd {
	cmd := redis.NewStringCmd(ctx)
	// Redis reads the key when the command reaches it; only the reply is slow.
	f.mu.Lock()
	entry, ok := f.keys[key]
	f.mu.Unlock()
	holdReply(ctx, f.readStall)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.gets++
	if err := ctx.Err(); err != nil {
		cmd.SetErr(err)
		return cmd
	}
	if f.err != nil {
		cmd.SetErr(f.err)
		return cmd
	}
	if !ok {
		cmd.SetErr(redis.Nil)
		return cmd
	}
	cmd.SetVal(entry.value)
	return cmd
}

func (f *fakeStreamDenyClient) MGet(ctx context.Context, keys ...string) *redis.SliceCmd {
	cmd := redis.NewSliceCmd(ctx)
	holdReply(ctx, f.readStall)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.mgets++
	if err := ctx.Err(); err != nil {
		cmd.SetErr(err)
		return cmd
	}
	if f.err != nil {
		cmd.SetErr(f.err)
		return cmd
	}
	values := make([]any, len(keys))
	for i, key := range keys {
		if entry, ok := f.keys[key]; ok {
			values[i] = entry.value
		}
	}
	cmd.SetVal(values)
	return cmd
}

func (f *fakeStreamDenyClient) counts() (gets, sets int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.gets, f.sets
}

func (f *fakeStreamDenyClient) setErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err = err
}

type streamDenyTestClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *streamDenyTestClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *streamDenyTestClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// countingHandler records how many warnings the marker emitted.
type countingHandler struct {
	slog.Handler
	mu    sync.Mutex
	count int
}

func (h *countingHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h *countingHandler) Handle(ctx context.Context, r slog.Record) error {
	h.mu.Lock()
	h.count++
	h.mu.Unlock()
	return h.Handler.Handle(ctx, r)
}

func (h *countingHandler) warnings() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.count
}

func newTestStreamDeny(t *testing.T) (*StreamDeny, *fakeStreamDenyClient, *streamDenyTestClock, *countingHandler) {
	t.Helper()
	client := newFakeStreamDenyClient()
	clock := &streamDenyTestClock{now: time.Unix(1_700_000_000, 0)}
	handler := &countingHandler{Handler: slog.DiscardHandler}
	deny := newStreamDeny(client, clock.Now)
	deny.log = slog.New(handler)
	return deny, client, clock, handler
}

func TestStreamDenyWritesMarkerWithTokenLifetime(t *testing.T) {
	deny, client, _, _ := newTestStreamDeny(t)
	deny.Deny(t.Context(), "sid-1")
	key, ok := client.keys["silo:streamauth:sid-1"]
	if !ok {
		t.Fatalf("marker key missing; keys = %v", client.keys)
	}
	if key.value != "deny" || key.ttl != MaxTokenTTL {
		t.Fatalf("marker = %+v, want value deny with TTL %s", key, MaxTokenTTL)
	}
	if !deny.Denied(t.Context(), "sid-1") {
		t.Fatal("denied session reported as allowed")
	}
	if gets, sets := client.counts(); gets != 0 || sets != 1 {
		t.Fatalf("gets = %d, sets = %d; want the deny to prime the cache with no lookup", gets, sets)
	}
	if deny.Denied(t.Context(), "sid-2") {
		t.Fatal("unrelated session reported as denied")
	}
	if deny.Denied(t.Context(), "") {
		t.Fatal("empty session id reported as denied")
	}
}

// A caller that disconnected has still ended the session, so its marker is
// written for the other servers. A stalled Redis holds a caller only briefly,
// and the marker still lands once Redis answers.
func TestStreamDenyWriteHasItsOwnTimeLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		deny, client, _, _ := newTestStreamDeny(t)
		gone, cancel := context.WithCancel(t.Context())
		cancel()
		deny.Deny(gone, "sid-1")
		if _, ok := client.keys[StreamDenyKey("sid-1")]; !ok {
			t.Fatal("no marker written for a caller that disconnected")
		}

		client.stall = 10 * time.Second
		start := time.Now()
		deny.Deny(t.Context(), "sid-2")
		if waited := time.Since(start); waited != streamDenyWriteWait {
			t.Fatalf("a stalled write held its caller for %s, want %s", waited, streamDenyWriteWait)
		}
		<-time.After(client.stall)
		synctest.Wait()
		if _, ok := client.keys[StreamDenyKey("sid-2")]; !ok {
			t.Fatal("the marker was dropped when its caller stopped waiting")
		}
	})
}

// A Redis that answers, but later than a segment request waits, still ends a
// session another server stopped: its next request is refused, stays refused
// when Redis then fails, and an open response is ended.
func TestStreamDenySlowRedisStillRefusesAStoppedSession(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		deny, client, clock, _ := newTestStreamDeny(t)
		client.readStall = 1500 * time.Millisecond
		client.keys[StreamDenyKey("sid-1")] = fakeStreamDenyKey{value: streamDenyValue}
		client.keys[StreamDenyKey("sid-2")] = fakeStreamDenyKey{value: streamDenyValue}

		streams := newOpenStreams(clock.Now)
		deny.SetOpenStreams(streams)
		start := time.Now()
		if deny.Denied(t.Context(), "sid-1") {
			t.Fatal("the first lookup did not fail open; the test would prove nothing")
		}
		if waited := time.Since(start); waited != time.Second {
			t.Fatalf("a slow lookup held its request for %s, want 1s", waited)
		}
		admitted, releaseAdmitted := streams.Watch(OpenStream{SessionID: "sid-1"})
		defer releaseAdmitted()
		<-time.After(client.readStall)
		synctest.Wait()
		if !deny.Denied(t.Context(), "sid-1") {
			t.Fatal("the marker arrived late and was dropped")
		}
		if !streamWasCut(admitted) {
			t.Fatal("the response let through before the marker arrived is still open")
		}
		client.setErr(errors.New("redis down"))
		clock.Advance(time.Hour)
		if !deny.Denied(t.Context(), "sid-1") {
			t.Fatal("a session known to be stopped was served again when Redis failed")
		}
		if denied, err := deny.Lookup(t.Context(), "sid-1"); err != nil || !denied {
			t.Fatalf("Lookup of a known stop = %v, %v", denied, err)
		}
		if denied, err := deny.LookupMany(t.Context(), []string{"sid-1"}); err != nil || len(denied) != 1 {
			t.Fatalf("LookupMany of a known stop = %v, %v", denied, err)
		}
		client.setErr(nil)

		open, release := streams.Watch(OpenStream{SessionID: "sid-2"})
		defer release()
		deny.recheckOpen(t.Context())
		if !streamWasCut(open) {
			t.Fatal("a slow recheck left a stopped session's response open")
		}
	})
}

// A proxy's sync that gave up on a slow Redis still learns of the stop: the
// read it started finishes, and the next sync has the answer.
func TestStreamDenyLookupManyOutlivesItsCaller(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		deny, client, _, _ := newTestStreamDeny(t)
		client.readStall = 8 * time.Second
		client.keys[StreamDenyKey("sid-1")] = fakeStreamDenyKey{value: streamDenyValue}
		if _, err := deny.LookupMany(t.Context(), []string{"sid-1"}); err == nil {
			t.Fatal("the first sync did not give up; the test would prove nothing")
		}
		<-time.After(client.readStall)
		client.setErr(errors.New("redis down"))
		if denied, err := deny.LookupMany(t.Context(), []string{"sid-1"}); err != nil || len(denied) != 1 {
			t.Fatalf("the next sync = %v, %v; want the stop the first one was reading", denied, err)
		}
	})
}

// Requests of one session share a read. A stop that lands while it is under way
// is noticed within the cache window of the read's start, not of its answer.
func TestStreamDenyLookupAgesFromItsStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := newFakeStreamDenyClient()
		deny := newStreamDeny(client, time.Now)
		client.readStall = 600 * time.Millisecond
		if deny.Denied(t.Context(), "sid-1") {
			t.Fatal("unmarked session reported as denied")
		}
		client.mu.Lock()
		client.keys[StreamDenyKey("sid-1")] = fakeStreamDenyKey{value: streamDenyValue}
		client.mu.Unlock()
		<-time.After(streamDenyCacheTTL - client.readStall)
		if !deny.Denied(t.Context(), "sid-1") {
			t.Fatal("an answer was used longer than the cache window after it was read")
		}
	})
}

// A long list is read in batches at once: a proxy's sync that takes several
// still answers within the time one slow reply needs.
func TestStreamDenyLookupManyReadsBatchesAtOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		deny, client, _, _ := newTestStreamDeny(t)
		client.readStall = 2 * time.Second
		ids := make([]string, 2*streamDenyRecheckBatch+1)
		for i := range ids {
			ids[i] = fmt.Sprintf("sid-%d", i)
		}
		last := ids[len(ids)-1]
		client.keys[StreamDenyKey(last)] = fakeStreamDenyKey{value: streamDenyValue}
		start := time.Now()
		denied, err := deny.LookupMany(t.Context(), ids)
		if err != nil || len(denied) != 1 || denied[0] != last {
			t.Fatalf("LookupMany = %v, %v; want %s", denied, err, last)
		}
		if waited := time.Since(start); waited != client.readStall {
			t.Fatalf("three batches took %s, want one reply's %s", waited, client.readStall)
		}
	})
}

// A response can register after the cut of its stop is forgotten, with the
// denial still known here. The next recheck ends it without asking Redis.
func TestStreamDenyRecheckEndsAResponseOfAKnownStop(t *testing.T) {
	deny, client, clock, _ := newTestStreamDeny(t)
	streams := newOpenStreams(clock.Now)
	deny.SetOpenStreams(streams)
	deny.Deny(t.Context(), "sid-1")
	clock.Advance(openStreamCutMemory)
	late, release := streams.Watch(OpenStream{SessionID: "sid-1"})
	defer release()
	client.setErr(errors.New("redis down"))
	deny.recheckOpen(t.Context())
	if !streamWasCut(late) {
		t.Fatal("the recheck left a known stop's response open")
	}
}

// Past streamDenyKeepMax entries a denial is kept for a shorter time, which
// must not shorten one already kept for longer.
func TestStreamDenyFullCacheKeepsAnEarlierDenial(t *testing.T) {
	deny, client, clock, _ := newTestStreamDeny(t)
	deny.remember("sid-1", true)
	for i := range streamDenyKeepMax {
		deny.remember(fmt.Sprintf("other-%d", i), true)
	}
	deny.remember("sid-1", true)
	client.setErr(errors.New("redis down"))
	clock.Advance(streamDenyKeepMin)
	if !deny.Denied(t.Context(), "sid-1") {
		t.Fatal("a repeated denial cut short the one already kept")
	}
	if deny.Denied(t.Context(), fmt.Sprintf("other-%d", streamDenyKeepMax-1)) {
		t.Fatal("a denial past the size limit was kept as long as the others")
	}
}

func TestStreamDenyCachesLookupsPerSession(t *testing.T) {
	deny, client, clock, _ := newTestStreamDeny(t)
	for range 3 {
		if deny.Denied(t.Context(), "sid-1") {
			t.Fatal("unmarked session reported as denied")
		}
	}
	if gets, _ := client.counts(); gets != 1 {
		t.Fatalf("gets = %d, want one lookup within the cache window", gets)
	}
	// Another replica writes the marker; this replica keeps its cached
	// answer until the window elapses, then sees the marker.
	client.keys[StreamDenyKey("sid-1")] = fakeStreamDenyKey{value: "deny", ttl: MaxTokenTTL}
	if deny.Denied(t.Context(), "sid-1") {
		t.Fatal("cached answer changed before the window elapsed")
	}
	clock.Advance(streamDenyCacheTTL)
	if !deny.Denied(t.Context(), "sid-1") {
		t.Fatal("marker not seen after the cache window elapsed")
	}
	if gets, _ := client.counts(); gets != 2 {
		t.Fatalf("gets = %d, want a second lookup after expiry", gets)
	}
	// Sessions are cached independently.
	if deny.Denied(t.Context(), "sid-2") {
		t.Fatal("unrelated session reported as denied")
	}
	if gets, _ := client.counts(); gets != 3 {
		t.Fatalf("gets = %d, want a lookup for the second session", gets)
	}
}

func TestStreamDenyFailsOpenAndRateLimitsWarnings(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		deny, client, clock, handler := newTestStreamDeny(t)
		client.setErr(errors.New("redis down"))

		if deny.Denied(t.Context(), "sid-1") {
			t.Fatal("Redis error must fail open")
		}
		if deny.Denied(t.Context(), "sid-2") {
			t.Fatal("Redis error must fail open")
		}
		if handler.warnings() != 1 {
			t.Fatalf("warnings = %d, want one per minute", handler.warnings())
		}
		// The failed lookup is cached for the window so a broken Redis is not
		// hit on every request.
		deny.Denied(t.Context(), "sid-1")
		if gets, _ := client.counts(); gets != 2 {
			t.Fatalf("gets = %d, want failed lookups cached per session", gets)
		}

		clock.Advance(streamDenyWarnEvery)
		deny.Denied(t.Context(), "sid-1")
		if handler.warnings() != 2 {
			t.Fatalf("warnings = %d, want a second warning after a minute", handler.warnings())
		}

		// A failed write still denies locally, and shares the warning budget.
		deny.Deny(t.Context(), "sid-3")
		if !deny.Denied(t.Context(), "sid-3") {
			t.Fatal("local deny lost when the Redis write failed")
		}

		// Redis recovers while the write is still being retried, so its marker
		// lands. A stop that denies the session again shares that write, and
		// waits no longer than the first call did.
		start := time.Now()
		deny.Deny(t.Context(), "sid-3")
		if waited := time.Since(start); waited != 0 {
			t.Fatalf("a second Deny of one stop waited another %s", waited)
		}
		client.setErr(nil)
		deny.WaitWrites()
		if _, ok := client.keys[StreamDenyKey("sid-3")]; !ok {
			t.Fatal("the marker was given up while Redis was still coming back")
		}

		// A write that never lands logs once its time is up, in the same budget.
		client.setErr(errors.New("redis down"))
		deny.Deny(t.Context(), "sid-4")
		<-time.After(streamDenyWriteTimeout)
		synctest.Wait()
		if handler.warnings() != 2 {
			t.Fatalf("warnings = %d, want the failed write rate limited with lookups", handler.warnings())
		}
		clock.Advance(streamDenyWarnEvery)
		deny.Deny(t.Context(), "sid-5")
		<-time.After(streamDenyWriteTimeout)
		synctest.Wait()
		if handler.warnings() != 3 {
			t.Fatalf("warnings = %d, want a failed write logged", handler.warnings())
		}
		client.setErr(nil)

		// After the cache window, lookups resume and see the truth.
		client.mu.Lock()
		client.keys[StreamDenyKey("sid-1")] = fakeStreamDenyKey{value: "deny", ttl: MaxTokenTTL}
		client.mu.Unlock()
		clock.Advance(streamDenyCacheTTL)
		if !deny.Denied(t.Context(), "sid-1") {
			t.Fatal("marker not seen after Redis recovered")
		}
	})
}

func TestStreamDenyLeavesAbandonedLookupsUncached(t *testing.T) {
	deny, client, _, _ := newTestStreamDeny(t)
	client.keys[StreamDenyKey("sid-1")] = fakeStreamDenyKey{value: "deny", ttl: MaxTokenTTL}

	abandoned, cancel := context.WithCancel(t.Context())
	cancel()
	deny.Denied(abandoned, "sid-1")

	if !deny.Denied(t.Context(), "sid-1") {
		t.Fatal("a lookup the caller abandoned was cached as not denied")
	}
}

func TestStreamDenySweepsExpiredCacheEntries(t *testing.T) {
	deny, _, clock, _ := newTestStreamDeny(t)
	for i := range streamDenyCacheSweepAt {
		deny.Denied(t.Context(), fmt.Sprintf("sid-%d", i))
	}
	clock.Advance(streamDenyCacheTTL)
	deny.Denied(t.Context(), "fresh")
	deny.mu.Lock()
	size := len(deny.cache)
	deny.mu.Unlock()
	if size != 1 {
		t.Fatalf("cache size = %d, want expired entries swept on insert", size)
	}
}

// TestStreamDenyLookupSkipsTheCache pins that a writer acting for another
// replica's stop reads Redis itself: a "not denied" answer cached a moment
// before the stop must not hide it, and a failed read is reported.
func TestStreamDenyLookupSkipsTheCache(t *testing.T) {
	deny, client, _, _ := newTestStreamDeny(t)
	if deny.Denied(t.Context(), "session") {
		t.Fatal("unmarked session reported denied")
	}
	// Another replica stops the session.
	client.mu.Lock()
	client.keys[StreamDenyKey("session")] = fakeStreamDenyKey{value: streamDenyValue}
	client.mu.Unlock()
	if deny.Denied(t.Context(), "session") {
		t.Fatal("cached answer expected before the cache window ends")
	}
	if denied, err := deny.Lookup(t.Context(), "session"); err != nil || !denied {
		t.Fatalf("Lookup = %v, %v; want the marker another replica wrote", denied, err)
	}
	if denied, err := deny.Lookup(t.Context(), "other"); err != nil || denied {
		t.Fatalf("Lookup of an unmarked session = %v, %v", denied, err)
	}
	client.setErr(errors.New("redis down"))
	if _, err := deny.Lookup(t.Context(), "other"); err == nil {
		t.Fatal("a failed read was not reported")
	}
	var none *StreamDeny
	if denied, err := none.Lookup(t.Context(), "session"); err != nil || denied {
		t.Fatalf("nil store Lookup = %v, %v", denied, err)
	}
}

// The marker only answers the next request. The server that stops a session
// ends the responses it is still writing at once; another API server ends
// its own at its next recheck, which reads the markers of the ids with an
// open response and ends the denied ones.
func TestStreamDenyEndsOpenResponsesHereAndAtTheNextRecheckElsewhere(t *testing.T) {
	client := newFakeStreamDenyClient()
	clock := &streamDenyTestClock{now: time.Unix(1_700_000_000, 0)}
	newServer := func() (*StreamDeny, *OpenStreams) {
		deny := newStreamDeny(client, clock.Now)
		deny.log = slog.New(slog.DiscardHandler)
		streams := newOpenStreams(clock.Now)
		deny.SetOpenStreams(streams)
		return deny, streams
	}
	api, apiStreams := newServer()
	other, otherStreams := newServer()

	onAPI, releaseAPI := apiStreams.Watch(OpenStream{SessionID: "sid-1"})
	elsewhere, releaseElsewhere := otherStreams.Watch(OpenStream{SessionID: "sid-1"})
	unrelated, releaseUnrelated := otherStreams.Watch(OpenStream{SessionID: "sid-2"})
	defer releaseAPI()
	defer releaseElsewhere()
	defer releaseUnrelated()

	api.Deny(t.Context(), "sid-1")
	if !streamWasCut(onAPI) {
		t.Fatal("the server that denied the session kept writing its response")
	}
	if streamWasCut(elsewhere) {
		t.Fatal("another server's response ended before its recheck; the test would prove nothing")
	}
	other.recheckOpen(t.Context())
	if !streamWasCut(elsewhere) {
		t.Fatal("the recheck left a denied session's response open")
	}
	if streamWasCut(unrelated) {
		t.Fatal("the recheck ended a response of a session that is not denied")
	}
}

// A recheck with no open response reads nothing, and WatchOpen runs one
// every streamDenyOpenRecheck.
func TestStreamDenyWatchOpenRechecksOnlyWhatIsOpen(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := newFakeStreamDenyClient()
		deny := newStreamDeny(client, time.Now)
		deny.log = slog.New(slog.DiscardHandler)
		streams := NewOpenStreams()
		deny.SetOpenStreams(streams)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		deny.WatchOpen(ctx)

		time.Sleep(3 * streamDenyOpenRecheck) //nolint:forbidigo // synctest fake clock: advances three rechecks instantly
		synctest.Wait()
		client.mu.Lock()
		idle := client.mgets
		client.mu.Unlock()
		if idle != 0 {
			t.Fatalf("%d reads with nothing open", idle)
		}

		cut, release := streams.Watch(OpenStream{SessionID: "sid-1"})
		defer release()
		if _, err := client.Set(ctx, StreamDenyKey("sid-1"), streamDenyValue, MaxTokenTTL).Result(); err != nil {
			t.Fatal(err)
		}
		time.Sleep(streamDenyOpenRecheck) //nolint:forbidigo // synctest fake clock: advances one recheck instantly
		synctest.Wait()
		if !streamWasCut(cut) {
			t.Fatal("WatchOpen left a response of a session another server denied open")
		}
	})
}
