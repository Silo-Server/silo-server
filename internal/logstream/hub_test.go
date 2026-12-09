package logstream

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/redis/go-redis/v9"

	"github.com/Silo-Server/silo-server/internal/cache"
	"github.com/Silo-Server/silo-server/internal/config"
)

// stuckBus models an unreachable Redis: Publish waits until its context ends
// or the test releases it, then fails.
type stuckBus struct {
	release chan struct{}
	calls   chan struct{}
}

func newStuckBus() *stuckBus {
	return &stuckBus{release: make(chan struct{}), calls: make(chan struct{}, 1)}
}

func (b *stuckBus) Publish(ctx context.Context, _ string, _ cache.Event) error {
	select {
	case b.calls <- struct{}{}:
	default:
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-b.release:
		return errors.New("redis unreachable")
	}
}

func (b *stuckBus) Subscribe(context.Context, string, cache.EventHandler) error { return nil }
func (b *stuckBus) Close() error                                                { return nil }

func tailDrops(stream Stream, reason string) float64 {
	return testutil.ToFloat64(tailDropped.WithLabelValues(string(stream), reason))
}

// TestPublishAppendsDoesNotWaitOnAStuckEventBus publishes far more rows than
// the cross-node queue holds while every publish hangs. PublishAppends returns
// without waiting, local subscribers still get rows, and the overflow is
// counted.
func TestPublishAppendsDoesNotWaitOnAStuckEventBus(t *testing.T) {
	bus := newStuckBus()
	hub := NewHub("node-a", bus)
	defer hub.Close()
	defer close(bus.release)
	local, unsubscribe := hub.Subscribe(nil)
	defer unsubscribe()
	queueFull := tailDrops(StreamApp, tailDropQueueFull)

	const n = 3 * remoteQueueSize
	entries := make([]map[string]int, n)
	for i := range entries {
		entries[i] = map[string]int{"id": i}
	}
	<-publishOne(t, hub) // the publisher is now stuck on the bus
	start := time.Now()
	failed, err := PublishAppends(hub, StreamApp, entries)
	elapsed := time.Since(start)

	if failed != 0 || err != nil {
		t.Fatalf("failed = %d, err = %v", failed, err)
	}
	if elapsed > time.Second {
		t.Fatalf("PublishAppends took %v with the event bus stuck", elapsed)
	}
	if got := len(local); got != cap(local) {
		t.Fatalf("local subscriber got %d entries, want its full buffer of %d", got, cap(local))
	}
	if got := tailDrops(StreamApp, tailDropQueueFull) - queueFull; got != n-remoteQueueSize {
		t.Fatalf("queue_full drops = %v, want %d", got, n-remoteQueueSize)
	}
}

// publishOne publishes one row and returns a channel that fires once the
// publisher has handed it to the bus.
func publishOne(t *testing.T, hub *Hub) <-chan struct{} {
	t.Helper()
	if _, err := PublishAppends(hub, StreamApp, []int{0}); err != nil {
		t.Fatal(err)
	}
	bus := hub.eventBus.(*stuckBus)
	return bus.calls
}

type publishCountHook struct {
	publishes atomic.Int32
	checks    chan struct{}
}

func (h *publishCountHook) DialHook(next redis.DialHook) redis.DialHook { return next }
func (h *publishCountHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		err := next(ctx, cmd)
		switch cmd.Name() {
		case "publish":
			h.publishes.Add(1)
		case "evalsha":
			if len(cmd.Args()) > 1 && cmd.Args()[1] == tailerActiveScript.Hash() {
				select {
				case h.checks <- struct{}{}:
				default:
				}
			}
		}
		return err
	}
}
func (h *publishCountHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}

func waitChecks(t *testing.T, checks <-chan struct{}, n int) {
	t.Helper()
	timeout := time.After(2 * time.Second)
	for range n {
		select {
		case <-checks:
		case <-timeout:
			t.Fatalf("timed out waiting for %d presence checks", n)
		}
	}
}

func TestHubGatesPubSubOnRemoteTailerPresenceAndBatches(t *testing.T) {
	prevCheck := tailerPresenceCheckTTL
	tailerPresenceCheckTTL = 0
	t.Cleanup(func() { tailerPresenceCheckTTL = prevCheck })

	mr := miniredis.RunT(t)
	busA := cache.NewEventBus(config.RedisConfig{URL: "redis://" + mr.Addr()})
	t.Cleanup(func() { _ = busA.Close() })
	busB := cache.NewEventBus(config.RedisConfig{URL: "redis://" + mr.Addr()})
	t.Cleanup(func() { _ = busB.Close() })

	pubHook := &publishCountHook{checks: make(chan struct{}, 256)}
	busA.(*cache.RedisEventBus).RedisClient().AddHook(pubHook)

	hubA := NewHub("node-a", busA)
	t.Cleanup(hubA.Close)
	hubB := NewHub("node-b", busB)
	t.Cleanup(hubB.Close)
	if err := hubB.Start(t.Context()); err != nil {
		t.Fatalf("hubB.Start: %v", err)
	}

	// 1. With no remote tailers (even with a local tailer on hubA), hubA must
	// skip Redis PUBLISH completely while delivering locally.
	localCh, localUnsub := hubA.Subscribe(nil)
	defer localUnsub()

	entries := make([]map[string]int, 30)
	for i := range entries {
		entries[i] = map[string]int{"id": i}
	}
	if _, err := PublishAppends(hubA, StreamApp, entries); err != nil {
		t.Fatal(err)
	}
	for range len(entries) {
		<-localCh
	}
	waitChecks(t, pubHook.checks, len(entries))
	if got := pubHook.publishes.Load(); got != 0 {
		t.Fatalf("idle/local-only publishes = %d, want 0", got)
	}

	// 2. Subscribe a remote admin tailer on hubB (Subscribe synchronously writes
	// its presence marker). Publish 30 entries: hubB must receive all 30,
	// coalesced into far fewer than 30 Redis PUBLISH commands.
	remoteCh, remoteUnsub := hubB.Subscribe(nil)
	if _, err := PublishAppends(hubA, StreamApp, entries); err != nil {
		t.Fatal(err)
	}
	gotIDs := make([]int, 0, len(entries))
	timeout := time.After(2 * time.Second)
	for len(gotIDs) < len(entries) {
		select {
		case msg := <-remoteCh:
			var parsed struct {
				ID int `json:"id"`
			}
			if err := json.Unmarshal(msg.Entry, &parsed); err != nil {
				t.Fatalf("unmarshal remote entry: %v", err)
			}
			gotIDs = append(gotIDs, parsed.ID)
		case <-timeout:
			t.Fatalf("remote tailer received %d/%d entries", len(gotIDs), len(entries))
		}
	}
	for i, id := range gotIDs {
		if id != i {
			t.Fatalf("entry %d had id %d, want %d", i, id, i)
		}
	}
	pubs := pubHook.publishes.Load()
	if pubs == 0 || pubs >= int32(len(entries)) {
		t.Fatalf("batched Redis PUBLISH count = %d for %d entries, want 1..%d", pubs, len(entries), len(entries)-1)
	}

	// Drain any check signals recorded during phase 2 before measuring phase 3.
	for len(pubHook.checks) > 0 {
		<-pubHook.checks
	}

	// 3. After remote tailer unsubscribes (synchronously removes its presence
	// marker), publishes stop again.
	remoteUnsub()
	beforeIdle := pubHook.publishes.Load()
	if _, err := PublishAppends(hubA, StreamApp, entries[:10]); err != nil {
		t.Fatal(err)
	}
	for range 10 {
		<-localCh
	}
	waitChecks(t, pubHook.checks, 10)
	if afterIdle := pubHook.publishes.Load(); afterIdle != beforeIdle {
		t.Fatalf("publishes after remote tailer left = %d, want 0 additional", afterIdle-beforeIdle)
	}
}

type failPresenceBus struct {
	client    *redis.Client
	published chan cache.Event
}

func (b *failPresenceBus) Publish(_ context.Context, _ string, event cache.Event) error {
	b.published <- event
	return nil
}
func (b *failPresenceBus) Subscribe(context.Context, string, cache.EventHandler) error { return nil }
func (b *failPresenceBus) Close() error                                                { return nil }
func (b *failPresenceBus) RedisClient() *redis.Client                                  { return b.client }

// When the Redis presence check fails, the hub fails open and publishes the
// single-entry event rather than silencing live tails.
func TestHubPresenceCheckErrorFailsOpen(t *testing.T) {
	// Closed/unreachable Redis client makes the presence check return an error.
	badClient := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1", DialTimeout: 20 * time.Millisecond})
	t.Cleanup(func() { _ = badClient.Close() })

	bus := &failPresenceBus{client: badClient, published: make(chan cache.Event, 4)}
	hub := NewHub("node-a", bus)
	t.Cleanup(hub.Close)

	if err := hub.PublishAppend(StreamApp, map[string]int{"id": 7}); err != nil {
		t.Fatal(err)
	}
	select {
	case ev := <-bus.published:
		if ev.Type != cache.EventOperationalLogAppended {
			t.Fatalf("event type = %q", ev.Type)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("hub did not fail open when presence check errored")
	}
}

// Rapid unsubscribe + immediate resubscribe (such as reloading the Live Logs
// page) must never allow an exiting refresher's ZREM to delete the newly
// active subscriber's Redis presence marker.
func TestHubRapidUnsubscribeResubscribeKeepsPresenceMarker(t *testing.T) {
	prevCheck := tailerPresenceCheckTTL
	tailerPresenceCheckTTL = 0
	t.Cleanup(func() { tailerPresenceCheckTTL = prevCheck })

	mr := miniredis.RunT(t)
	busA := cache.NewEventBus(config.RedisConfig{URL: "redis://" + mr.Addr()})
	t.Cleanup(func() { _ = busA.Close() })
	busB := cache.NewEventBus(config.RedisConfig{URL: "redis://" + mr.Addr()})
	t.Cleanup(func() { _ = busB.Close() })

	hubA := NewHub("node-a", busA)
	t.Cleanup(hubA.Close)
	hubB := NewHub("node-b", busB)
	t.Cleanup(hubB.Close)
	if err := hubB.Start(t.Context()); err != nil {
		t.Fatalf("hubB.Start: %v", err)
	}

	// Simulate rapid 1 -> 0 -> 1 unsubscribe/resubscribe churn on hubB.
	var wg sync.WaitGroup
	var activeCh <-chan Message
	var activeUnsub func()
	for range 25 {
		if activeUnsub != nil {
			prev := activeUnsub
			wg.Go(prev)
		}
		activeCh, activeUnsub = hubB.Subscribe(nil)
	}
	wg.Wait()
	t.Cleanup(func() {
		if activeUnsub != nil {
			activeUnsub()
		}
	})

	// Directly invoke removeTailerPresence (as a late-exiting refresher goroutine
	// would after a new subscriber has already joined) and verify it is a no-op.
	hubB.removeTailerPresence()

	rdb := busB.(*cache.RedisEventBus).RedisClient()
	if _, err := rdb.ZScore(t.Context(), tailerPresenceKey, hubB.presenceID).Result(); err != nil {
		t.Fatalf("presence marker missing from Redis after resubscribe churn: %v", err)
	}

	if err := hubA.PublishAppend(StreamApp, map[string]int{"id": 99}); err != nil {
		t.Fatal(err)
	}
	select {
	case msg := <-activeCh:
		var parsed struct {
			ID int `json:"id"`
		}
		if err := json.Unmarshal(msg.Entry, &parsed); err != nil || parsed.ID != 99 {
			t.Fatalf("remote entry = %s, err=%v", msg.Entry, err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("remote subscriber did not receive log append after resubscribe churn")
	}
}
