package playback

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

// fakeStreamDenyClient stands in for the go-redis client: a key map with the
// TTL each SET carried, an injectable error, and call counts so tests can see
// when the cache short-circuits Redis. It is also the pub/sub lane of the
// deny notices: a published message reaches every subscriber before the
// publish returns.
type fakeStreamDenyClient struct {
	mu          sync.Mutex
	keys        map[string]fakeStreamDenyKey
	err         error
	gets        int
	sets        int
	subscribers []func(string)
	// publishDown fails every publish, as a Redis that refuses the channel
	// does; writes and reads still work.
	publishDown bool
}

type fakeStreamDenyKey struct {
	value string
	ttl   time.Duration
}

func newFakeStreamDenyClient() *fakeStreamDenyClient {
	return &fakeStreamDenyClient{keys: make(map[string]fakeStreamDenyKey)}
}

func (f *fakeStreamDenyClient) Set(ctx context.Context, key string, value any, expiration time.Duration) *redis.StatusCmd {
	cmd := redis.NewStatusCmd(ctx)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sets++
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
	entry, ok := f.keys[key]
	if !ok {
		cmd.SetErr(redis.Nil)
		return cmd
	}
	cmd.SetVal(entry.value)
	return cmd
}

func (f *fakeStreamDenyClient) MGet(ctx context.Context, keys ...string) *redis.SliceCmd {
	cmd := redis.NewSliceCmd(ctx)
	f.mu.Lock()
	defer f.mu.Unlock()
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

func (f *fakeStreamDenyClient) SetAndPublish(ctx context.Context, key string, value any, expiration time.Duration, _, message string) (setErr, publishErr error) {
	return f.Set(ctx, key, value, expiration).Err(), f.publish(message)
}

func (f *fakeStreamDenyClient) publish(message string) error {
	f.mu.Lock()
	if f.publishDown {
		f.mu.Unlock()
		return errors.New("publish refused")
	}
	subscribers := append([]func(string){}, f.subscribers...)
	f.mu.Unlock()
	for _, subscriber := range subscribers {
		subscriber(message)
	}
	return nil
}

func (f *fakeStreamDenyClient) subscribe(_ context.Context, handler func(string)) error {
	f.mu.Lock()
	f.subscribers = append(f.subscribers, handler)
	f.mu.Unlock()
	return nil
}

func (f *fakeStreamDenyClient) setPublishDown(down bool) {
	f.mu.Lock()
	f.publishDown = down
	f.mu.Unlock()
}

// lane is the notice lane a store follows on this client: the message is
// the payload itself.
func (f *fakeStreamDenyClient) lane() StreamDenyLane {
	return StreamDenyLane{Channel: "notices", Message: func(payload string) string { return payload }, Subscribe: f.subscribe}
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
	if handler.warnings() != 2 {
		t.Fatalf("warnings = %d, want the write failure rate limited with lookups", handler.warnings())
	}

	// Redis recovers: after the cache window, lookups resume and see the truth.
	client.setErr(nil)
	client.keys[StreamDenyKey("sid-1")] = fakeStreamDenyKey{value: "deny", ttl: MaxTokenTTL}
	clock.Advance(streamDenyCacheTTL)
	if !deny.Denied(t.Context(), "sid-1") {
		t.Fatal("marker not seen after Redis recovered")
	}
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

// followTestStreamDeny returns a store on client that follows its notice
// lane and ends the responses in the registry it returns. The test runs the
// store's rechecks.
func followTestStreamDeny(t *testing.T, client *fakeStreamDenyClient, clock *streamDenyTestClock) (*StreamDeny, *OpenStreams) {
	t.Helper()
	deny := newStreamDeny(client, clock.Now)
	deny.log = slog.New(slog.DiscardHandler)
	streams := newOpenStreams(clock.Now)
	deny.SetOpenStreams(streams)
	if err := deny.attach(t.Context(), client.lane()); err != nil {
		t.Fatal(err)
	}
	return deny, streams
}

// The marker only answers the next request. The server that stops a session
// and every node that serves it must also end the responses they are still
// writing, which the notice carries to the nodes that did not write it.
func TestStreamDenyEndsOpenResponsesHereAndOnOtherNodes(t *testing.T) {
	client := newFakeStreamDenyClient()
	clock := &streamDenyTestClock{now: time.Unix(1_700_000_000, 0)}
	api, apiStreams := followTestStreamDeny(t, client, clock)
	_, proxyStreams := followTestStreamDeny(t, client, clock)

	onAPI, releaseAPI := apiStreams.Watch(OpenStream{SessionID: "sid-1"})
	onProxy, releaseProxy := proxyStreams.Watch(OpenStream{SessionID: "sid-1"})
	other, releaseOther := proxyStreams.Watch(OpenStream{SessionID: "sid-2"})
	defer releaseAPI()
	defer releaseProxy()
	defer releaseOther()

	api.Deny(t.Context(), "sid-1")
	if !streamWasCut(onAPI) {
		t.Fatal("the server that denied the session kept writing its response")
	}
	if !streamWasCut(onProxy) {
		t.Fatal("another node kept writing a response of the denied session")
	}
	if streamWasCut(other) {
		t.Fatal("the deny ended a response of another session")
	}
}

// Pub/sub does not replay: a node whose subscription was down when the
// notice went out never hears it. The recheck reads the markers of the ids
// with an open response and ends the denied ones.
func TestStreamDenyRecheckEndsOpenResponsesAfterAMissedNotice(t *testing.T) {
	client := newFakeStreamDenyClient()
	clock := &streamDenyTestClock{now: time.Unix(1_700_000_000, 0)}
	api, _ := followTestStreamDeny(t, client, clock)
	proxy, proxyStreams := followTestStreamDeny(t, client, clock)

	denied, releaseDenied := proxyStreams.Watch(OpenStream{SessionID: "sid-1"})
	other, releaseOther := proxyStreams.Watch(OpenStream{SessionID: "sid-2"})
	defer releaseDenied()
	defer releaseOther()

	client.setPublishDown(true)
	api.Deny(t.Context(), "sid-1")
	if streamWasCut(denied) {
		t.Fatal("the response ended without a notice; the test would prove nothing")
	}
	proxy.recheckOpen(t.Context())
	if !streamWasCut(denied) {
		t.Fatal("the recheck left a denied session's response open")
	}
	if streamWasCut(other) {
		t.Fatal("the recheck ended a response of a session that is not denied")
	}
}
