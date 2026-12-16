package playback

import (
	"context"
	"encoding/json"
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
	// writers is the subscriber count of the writers' channel, and
	// writersErr fails the count.
	writers    int64
	writersErr error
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

func (f *fakeStreamDenyClient) Publish(ctx context.Context, _ string, message any) *redis.IntCmd {
	cmd := redis.NewIntCmd(ctx)
	if err := f.publish(fmt.Sprint(message)); err != nil {
		cmd.SetErr(err)
	}
	return cmd
}

func (f *fakeStreamDenyClient) PubSubNumSub(ctx context.Context, channels ...string) *redis.MapStringIntCmd {
	cmd := redis.NewMapStringIntCmd(ctx)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.writersErr != nil {
		cmd.SetErr(f.writersErr)
		return cmd
	}
	counts := make(map[string]int64, len(channels))
	for _, channel := range channels {
		counts[channel] = f.writers
	}
	cmd.SetVal(counts)
	return cmd
}

func (f *fakeStreamDenyClient) setWriters(writers int64, err error) {
	f.mu.Lock()
	f.writers, f.writersErr = writers, err
	f.mu.Unlock()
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

// lane is the notice lane a store follows on this client, as a store that
// writes deny markers or as one that only reads them: the message is the
// payload itself.
func (f *fakeStreamDenyClient) lane(writer bool) StreamDenyLane {
	return StreamDenyLane{
		Channel: "notices", Message: func(payload string) string { return payload }, Subscribe: f.subscribe,
		Writer: writer, WriterChannel: "writers",
	}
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
// lane, as a proxy does, and ends the responses in the registry it returns.
// The test publishes the store's heartbeat, counts its writers and runs its
// rechecks.
func followTestStreamDeny(t *testing.T, client *fakeStreamDenyClient, clock *streamDenyTestClock) (*StreamDeny, *OpenStreams) {
	t.Helper()
	return followTestStreamDenyAs(t, client, clock, false)
}

// followTestStreamDenyWriter is followTestStreamDeny for a store that writes
// deny markers, as an API server does.
func followTestStreamDenyWriter(t *testing.T, client *fakeStreamDenyClient, clock *streamDenyTestClock) (*StreamDeny, *OpenStreams) {
	t.Helper()
	return followTestStreamDenyAs(t, client, clock, true)
}

func followTestStreamDenyAs(t *testing.T, client *fakeStreamDenyClient, clock *streamDenyTestClock, writer bool) (*StreamDeny, *OpenStreams) {
	t.Helper()
	deny := newStreamDeny(client, clock.Now)
	deny.log = slog.New(slog.DiscardHandler)
	streams := newOpenStreams(clock.Now)
	deny.SetOpenStreams(streams)
	if err := deny.attach(t.Context(), client.lane(writer)); err != nil {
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

// beatFor moves the clock forward by d, one heartbeat interval at a time. At
// each step every store counts the writers and publishes its heartbeat, as
// their run loops do, only more often than a loop counts. A zero d does one
// round now.
func beatFor(t *testing.T, clock *streamDenyTestClock, d time.Duration, stores ...*StreamDeny) {
	t.Helper()
	for elapsed := time.Duration(0); ; elapsed += streamDenyBeatEvery {
		for _, store := range stores {
			store.countWriters(t.Context())
			store.beat(t.Context())
		}
		if elapsed >= d {
			return
		}
		clock.Advance(streamDenyBeatEvery)
	}
}

// newFedTestStores returns an API server's store and a proxy's on one Redis,
// both fed: each hears its own heartbeat and the one writer's.
func newFedTestStores(t *testing.T) (client *fakeStreamDenyClient, clock *streamDenyTestClock, api, proxy *StreamDeny, proxyStreams *OpenStreams) {
	t.Helper()
	client = newFakeStreamDenyClient()
	client.setWriters(1, nil)
	clock = &streamDenyTestClock{now: time.Unix(1_700_000_000, 0)}
	api, _ = followTestStreamDenyWriter(t, client, clock)
	proxy, proxyStreams = followTestStreamDeny(t, client, clock)
	beatFor(t, clock, 0, api, proxy)
	if !api.Fed() || !proxy.Fed() {
		t.Fatalf("stores that hear themselves and the one writer are not fed: api %v, proxy %v", api.Fed(), proxy.Fed())
	}
	return client, clock, api, proxy, proxyStreams
}

// While a store is fed, a "not denied" answer serves every segment request
// of the next half minute from the cache, and the notice of a deny still
// overrides it at once. The window is then only the bound for a notice lost
// without trace.
func TestStreamDenyFedAnswerOutlivesSegmentsUntilANoticeOverridesIt(t *testing.T) {
	client, clock, api, proxy, _ := newFedTestStores(t)
	if proxy.Denied(t.Context(), "sid-1") || proxy.Denied(t.Context(), "sid-2") {
		t.Fatal("unmarked session reported as denied")
	}
	// A deny whose notice is lost without trace: the marker appears with no
	// notice and no gap in any store's sequence.
	client.mu.Lock()
	client.keys[StreamDenyKey("sid-2")] = fakeStreamDenyKey{value: streamDenyValue, ttl: MaxTokenTTL}
	client.mu.Unlock()

	beatFor(t, clock, streamDenyFedCacheTTL-streamDenyBeatEvery, api, proxy)
	if proxy.Denied(t.Context(), "sid-1") || proxy.Denied(t.Context(), "sid-2") {
		t.Fatal("a cached answer changed inside the fed window")
	}
	if gets, _ := client.counts(); gets != 2 {
		t.Fatalf("gets = %d, want one lookup per session for the whole fed window", gets)
	}

	api.Deny(t.Context(), "sid-1")
	if !proxy.Denied(t.Context(), "sid-1") {
		t.Fatal("a cached answer outlived the notice of its session's deny")
	}
	if gets, _ := client.counts(); gets != 2 {
		t.Fatalf("gets = %d, want the notice to override the answer without a lookup", gets)
	}

	beatFor(t, clock, streamDenyBeatEvery, api, proxy)
	if !proxy.Denied(t.Context(), "sid-2") {
		t.Fatal("a deny whose notice was lost was not seen once the fed window elapsed")
	}
}

// A store whose subscription died hears no notice, and its own heartbeat
// stops coming back. It must fall back to the short window on its own, so a
// deny it never heard of still takes effect as fast as it did without
// notices.
func TestStreamDenyKeepsTheShortWindowOnceNoticesStopArriving(t *testing.T) {
	client, clock, api, proxy, _ := newFedTestStores(t)
	if proxy.Denied(t.Context(), "sid-1") {
		t.Fatal("unmarked session reported as denied")
	}

	client.setPublishDown(true)
	api.Deny(t.Context(), "sid-1")
	if proxy.Denied(t.Context(), "sid-1") {
		t.Fatal("the answer changed without a notice; the test would prove nothing")
	}
	beatFor(t, clock, streamDenyCacheTTL, api, proxy)
	if !proxy.Denied(t.Context(), "sid-1") {
		t.Fatal("a store that stopped hearing notices kept its cached answer past the short window")
	}
}

// A server can write markers and publish nothing: one on a build from before
// the notices, or one that Redis lets write keys and not publish. Its denies
// leave no gap in any sequence, so a store trusts the notices only while it
// hears a heartbeat from as many writers as the writers' channel has
// subscribers. When it cannot count them it trusts none.
func TestStreamDenyKeepsTheShortWindowWhileAWriterIsSilent(t *testing.T) {
	client, clock, api, proxy, _ := newFedTestStores(t)
	if proxy.Denied(t.Context(), "sid-1") {
		t.Fatal("unmarked session reported as denied")
	}

	// A second writer subscribes and publishes no heartbeat. It denies a
	// session: the marker appears with no notice.
	client.setWriters(2, nil)
	client.mu.Lock()
	client.keys[StreamDenyKey("sid-1")] = fakeStreamDenyKey{value: streamDenyValue, ttl: MaxTokenTTL}
	client.mu.Unlock()
	beatFor(t, clock, streamDenyCacheTTL, api, proxy)
	if proxy.Fed() {
		t.Fatal("a store that hears one of two subscribed writers counts as fed")
	}
	if !proxy.Denied(t.Context(), "sid-1") {
		t.Fatal("a silent writer's deny was not seen within the short window")
	}

	client.setWriters(1, nil)
	beatFor(t, clock, 0, api, proxy)
	if !proxy.Fed() {
		t.Fatal("a store that hears every subscribed writer again is not fed")
	}
	client.setWriters(1, errors.New("NOPERM"))
	beatFor(t, clock, 0, api, proxy)
	if proxy.Fed() {
		t.Fatal("a store that could not count the writers counts as fed")
	}
}

// A notice can be lost in a gap too short for the heartbeat to show: the
// publish fails, or the subscription reconnects between two heartbeats. The
// publisher's next notice arrives out of sequence, and every answer read
// before it is read again.
func TestStreamDenyRereadsCachedAnswersAfterAMissedNotice(t *testing.T) {
	client, _, api, proxy, proxyStreams := newFedTestStores(t)
	if proxy.Denied(t.Context(), "sid-1") {
		t.Fatal("unmarked session reported as denied")
	}
	open, release := proxyStreams.Watch(OpenStream{SessionID: "sid-1"})
	defer release()
	select {
	case <-proxy.recheck:
		// Becoming fed asked for a reread, as it should; this test is about
		// the next one.
	default:
	}

	client.setPublishDown(true)
	api.Deny(t.Context(), "sid-1")
	client.setPublishDown(false)
	api.beat(t.Context())

	if !proxy.Denied(t.Context(), "sid-1") {
		t.Fatal("an answer read before a missed notice was still answered from")
	}
	select {
	case <-proxy.recheck:
	default:
		t.Fatal("a missed notice did not ask for a reread of the open responses' markers")
	}
	proxy.recheckOpen(t.Context())
	if !streamWasCut(open) {
		t.Fatal("the reread left the denied session's response open")
	}
}

// Giving up every cached answer is for the moment a store becomes fed again.
// A store whose own heartbeats all arrive late is not fed, and stays on the
// short window: each late heartbeat must not count as the end of a silence
// and give up the cache and reread the open responses once more.
func TestStreamDenyGivesUpCachedAnswersOnceWhenItBecomesFed(t *testing.T) {
	client := newFakeStreamDenyClient()
	clock := &streamDenyTestClock{now: time.Unix(1_700_000_000, 0)}
	deny, _ := followTestStreamDenyWriter(t, client, clock)
	deny.countWriters(t.Context())
	epoch := func() uint64 {
		deny.mu.Lock()
		defer deny.mu.Unlock()
		return deny.epoch
	}
	rereads := func() (asked int) {
		for {
			select {
			case <-deny.recheck:
				asked++
			default:
				return asked
			}
		}
	}
	// ownHeartbeat delivers one of the store's own heartbeats, published
	// late ago.
	seq := uint64(0)
	ownHeartbeat := func(late time.Duration) {
		seq++
		payload, err := json.Marshal(streamDenyNotice{Source: deny.source, Seq: seq, At: int64(deny.elapsed() - late), Writer: true})
		if err != nil {
			t.Fatal(err)
		}
		deny.handleNotice(string(payload))
	}

	start := epoch()
	for range 20 {
		clock.Advance(streamDenyBeatEvery)
		deny.countWriters(t.Context())
		ownHeartbeat(streamDenyCacheTTL)
	}
	if deny.Fed() || epoch() != start || rereads() != 0 {
		t.Fatalf("ten seconds of heartbeats two seconds late: fed %v, gave up the cache %d times, asked for %d rereads; want unfed and neither",
			deny.Fed(), epoch()-start, rereads())
	}
	for range 4 {
		clock.Advance(streamDenyBeatEvery)
		ownHeartbeat(0)
	}
	if gaveUp, asked := epoch()-start, rereads(); !deny.Fed() || gaveUp != 1 || asked != 1 {
		t.Fatalf("heartbeats on time again: fed %v, gave up the cache %d times, asked for %d rereads; want fed and once each", deny.Fed(), gaveUp, asked)
	}
}

// A heartbeat carries when it was published as the time since its store was
// built, which a step of the wall clock does not move. A store whose wall
// clock steps back a minute goes on hearing its heartbeats on time.
func TestStreamDenyStaysFedWhenTheWallClockStepsBack(t *testing.T) {
	client := newFakeStreamDenyClient()
	wall := &streamDenyTestClock{now: time.Unix(1_700_000_000, 0)}
	steady := &streamDenyTestClock{now: time.Unix(0, 0)}
	deny, _ := followTestStreamDenyWriter(t, client, wall)
	built := steady.Now()
	deny.elapsed = func() time.Duration { return steady.Now().Sub(built) }
	tick := func() {
		wall.Advance(streamDenyBeatEvery)
		steady.Advance(streamDenyBeatEvery)
		deny.countWriters(t.Context())
		deny.beat(t.Context())
	}
	for range 4 {
		tick()
	}
	deny.mu.Lock()
	epoch := deny.epoch
	deny.mu.Unlock()
	if !deny.Fed() {
		t.Fatal("a store that hears its own heartbeats is not fed")
	}

	wall.Advance(-time.Minute)
	for range 4 {
		tick()
		if !deny.Fed() {
			t.Fatal("a wall clock that stepped back made a store stop trusting heartbeats that arrive on time")
		}
	}
	deny.mu.Lock()
	defer deny.mu.Unlock()
	if deny.epoch != epoch {
		t.Fatalf("the step gave up the cache %d times, want none", deny.epoch-epoch)
	}
}

// Follow's loop is what publishes the heartbeat, counts the writers and acts
// on a missed notice in a running server: the stores become fed by
// themselves, and the response of a session whose deny a store never heard
// ends at the publisher's next heartbeat.
func TestStreamDenyFollowFeedsTheStoreAndRereadsAfterAMissedNotice(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := newFakeStreamDenyClient()
		client.setWriters(1, nil)
		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		follow := func(writer bool) (*StreamDeny, *OpenStreams) {
			deny := newStreamDeny(client, time.Now)
			deny.log = slog.New(slog.DiscardHandler)
			streams := NewOpenStreams()
			deny.SetOpenStreams(streams)
			if err := deny.Follow(ctx, client.lane(writer)); err != nil {
				t.Fatal(err)
			}
			return deny, streams
		}
		api, _ := follow(true)
		proxy, proxyStreams := follow(false)

		time.Sleep(streamDenyBeatEvery) //nolint:forbidigo // synctest's fake clock: the loops' next heartbeat
		synctest.Wait()
		if !api.Fed() || !proxy.Fed() {
			t.Fatalf("stores that hear themselves and the one writer are not fed: api %v, proxy %v", api.Fed(), proxy.Fed())
		}
		open, release := proxyStreams.Watch(OpenStream{SessionID: "sid-1"})
		defer release()

		client.setPublishDown(true)
		api.Deny(ctx, "sid-1")
		client.setPublishDown(false)
		time.Sleep(streamDenyBeatEvery) //nolint:forbidigo // synctest's fake clock: the loops' next heartbeat
		synctest.Wait()
		if !streamWasCut(open) {
			t.Fatal("the response of a session whose deny notice was lost stayed open past the next heartbeat")
		}
	})
}
