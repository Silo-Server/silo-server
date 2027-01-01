package cache

import (
	"context"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"

	"github.com/Silo-Server/silo-server/internal/config"
)

// Runs without a Redis server: the name Redis receives must carry the database
// number that the same connection selected.
func TestRedisEventBusSendsScopedChannelToRedis(t *testing.T) {
	bare := []string{"SUBSCRIBE silo:admin on database 0", "PUBLISH silo:admin on database 0"}
	db5 := []string{"SUBSCRIBE silo:admin@db5 on database 5", "PUBLISH silo:admin@db5 on database 5"}
	for _, tc := range []struct {
		name string
		path string
		db   string
		want []string
		bare bool
	}{
		{"database 3", "/3", "", []string{"SUBSCRIBE silo:admin@db3 on database 3", "PUBLISH silo:admin@db3 on database 3"}, false},
		{"database 0", "/0", "", bare, false},
		{"no database number", "", "", bare, false},
		{"negative database number", "/-1", "", bare, false},
		{"redis.db replaces the number in the URL", "/3", "5", db5, false},
		{"redis.db on a URL without a number", "", "5", db5, false},
		{"redis.db 0 replaces the number in the URL", "/3", "0", bare, false},
		{"redis.db on a bare address", "", "5", db5, true},
		{"normalized redis.db on a bare address", "", " 05 ", db5, true},
		{"redis.db 0 on a bare address", "", "0", bare, true},
		{"no redis.db on a bare address", "", "", bare, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := startRESPTestServer(t, nil, respTestRedis)
			redisURL := "redis://" + server.addr + tc.path
			if tc.bare {
				redisURL = server.addr
			}
			bus := newRedisEventBus(config.RedisConfig{URL: redisURL, DB: tc.db})
			t.Cleanup(func() { _ = bus.Close() })

			if err := bus.Subscribe(t.Context(), ChannelAdmin, func(Event) {}); err != nil {
				t.Fatalf("subscribe: %v", err)
			}
			if err := bus.Publish(t.Context(), ChannelAdmin, Event{Type: EventSettingsChanged}); err != nil {
				t.Fatalf("publish: %v", err)
			}
			if got := server.pubsub(); !slices.Equal(got, tc.want) {
				t.Errorf("Redis received %q, want %q", got, tc.want)
			}
		})
	}
}

// A paused or overloaded Redis keeps its connections open and answers nothing.
// A publish must then end at its caller's deadline, not at the read timeout.
func TestRedisEventBusPublishEndsAtTheCallersDeadline(t *testing.T) {
	for _, tc := range []struct{ name, scheme, query string }{
		{"URL", "redis://", "?read_timeout=5s"},
		{"bare address", "", ""}, // go-redis's default read timeout is 5 seconds
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var silent atomic.Bool
			server := startRESPTestServer(t, nil, func(args []string) (string, bool) {
				return "", silent.Load() && args[0] == "PUBLISH"
			})
			bus := newRedisEventBus(config.RedisConfig{URL: tc.scheme + server.addr + tc.query})
			t.Cleanup(func() { _ = bus.Close() })
			// Open the connection first, so the deadline can only end the wait
			// for the answer.
			if err := bus.Publish(t.Context(), ChannelCatalog, Event{Type: EventScanComplete}); err != nil {
				t.Fatalf("publish to a healthy server: %v", err)
			}

			silent.Store(true)
			ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
			defer cancel()
			start := time.Now()
			if err := bus.Publish(ctx, ChannelCatalog, Event{Type: EventScanComplete}); err == nil {
				t.Fatal("publish to a silent server succeeded")
			}
			if took := time.Since(start); took > 3*time.Second {
				t.Errorf("publish took %s with a 200ms deadline", took)
			}
		})
	}
}

func TestRedisEventBusFullQueueDoesNotBlockHealthySubscribers(t *testing.T) {
	mr := miniredis.RunT(t)
	bus := newRedisEventBus(config.RedisConfig{URL: "redis://" + mr.Addr()})
	t.Cleanup(func() { _ = bus.Close() })

	const totalEvents = eventDispatchBuffer + 15

	blockSlow := make(chan struct{})
	var releaseOnce sync.Once
	releaseSlow := func() { releaseOnce.Do(func() { close(blockSlow) }) }
	t.Cleanup(releaseSlow)

	slowStarted := make(chan struct{}, 1)
	slowGot := make(chan string, totalEvents)
	fastGot := make(chan string, totalEvents)

	if err := bus.Subscribe(t.Context(), ChannelAdmin, func(e Event) {
		if e.Payload == "0" {
			slowStarted <- struct{}{}
			<-blockSlow
		}
		slowGot <- e.Payload
	}); err != nil {
		t.Fatalf("subscribe slow handler: %v", err)
	}
	if err := bus.Subscribe(t.Context(), ChannelAdmin, func(e Event) {
		fastGot <- e.Payload
	}); err != nil {
		t.Fatalf("subscribe fast handler: %v", err)
	}

	// Publish event 0 and wait until the slow handler is blocked inside its
	// callback and the fast handler has consumed event 0 before starting the
	// overflow burst.
	if err := bus.Publish(t.Context(), ChannelAdmin, Event{Type: EventSettingsChanged, Payload: "0"}); err != nil {
		t.Fatalf("publish event 0: %v", err)
	}
	select {
	case <-slowStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for slow handler to start")
	}
	select {
	case got := <-fastGot:
		if got != "0" {
			t.Fatalf("fast handler event 0 = %q, want \"0\"", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for fast handler event 0")
	}

	// Overflow the slow subscriber's queue while it stays blocked. Synchronize
	// each fast receipt so scheduler delays cannot overflow the fast subscriber's
	// own bounded queue.
	for i := 1; i < totalEvents; i++ {
		want := strconv.Itoa(i)
		if err := bus.Publish(t.Context(), ChannelAdmin, Event{
			Type:    EventSettingsChanged,
			Payload: want,
		}); err != nil {
			t.Fatalf("publish event %d: %v", i, err)
		}
		select {
		case got := <-fastGot:
			if got != want {
				t.Fatalf("fast handler event %d = %q, want %q", i, got, want)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("fast handler stalled at event %d/%d behind full slow subscriber queue", i, totalEvents)
		}
	}

	// Release the slow subscriber and verify it retained event 0 (in flight)
	// followed by the newest eventDispatchBuffer events in FIFO order, so the
	// final event in the burst is never lost.
	releaseSlow()
	slowDeadline := time.After(2 * time.Second)
	select {
	case got := <-slowGot:
		if got != "0" {
			t.Fatalf("slow handler first event = %q, want \"0\"", got)
		}
	case <-slowDeadline:
		t.Fatal("slow handler did not finish event 0 after unblock")
	}
	firstRetained := totalEvents - eventDispatchBuffer
	for i := firstRetained; i < totalEvents; i++ {
		select {
		case got := <-slowGot:
			want := strconv.Itoa(i)
			if got != want {
				t.Fatalf("slow handler retained event = %q, want %q", got, want)
			}
		case <-slowDeadline:
			t.Fatalf("slow handler drained only up to event %d/%d after unblock", i, totalEvents)
		}
	}
}
