package cache

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"

	"github.com/Silo-Server/silo-server/internal/config"
)

func TestRedisClientsTakeDatabaseNumberFromRedisDB(t *testing.T) {
	for _, cfg := range []config.RedisConfig{
		{URL: "redis://localhost:6379", DB: "5"},
		{URL: "redis://localhost:6379/7", DB: "5"},
		{URL: "redis://sentinel-1:26379/7?master_name=mymaster", DB: "5"},
	} {
		bus := newRedisEventBus(cfg)
		if bus.db != 5 {
			t.Errorf("newRedisEventBus(%+v) scopes channels to database %d, want redis.db's 5", cfg, bus.db)
		}
		if err := bus.Close(); err != nil {
			t.Errorf("close bus for %+v: %v", cfg, err)
		}

		client, err := NewRedisClientForRole(cfg, "test")
		if err != nil {
			t.Fatalf("NewRedisClientForRole(%+v): %v", cfg, err)
		}
		if got := client.Options().DB; got != 5 {
			t.Errorf("NewRedisClientForRole(%+v) selects database %d, want redis.db's 5", cfg, got)
		}
		if err := client.Close(); err != nil {
			t.Errorf("close client for %+v: %v", cfg, err)
		}
	}

	// The URL is fine here, so the error must not blame it.
	client, err := NewRedisClientForRole(config.RedisConfig{URL: "redis://localhost:6379/7", DB: "five"}, "test")
	if err == nil {
		_ = client.Close()
		t.Fatal("NewRedisClientForRole built a client for a redis.db that is not a number")
	}
	if got := err.Error(); !strings.Contains(got, config.RedisDBSettingKey) || strings.Contains(got, "redis URL") {
		t.Errorf("error for a redis.db that is not a number = %q, want one that names redis.db and not the URL", got)
	}
}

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

func TestRedisEventBusSharesOneConnectionPerChannelAndFansOut(t *testing.T) {
	// Verify connection sharing: 5 Subscribe calls across 2 channels open
	// exactly 2 Redis pub/sub connections and send SUBSCRIBE once per channel.
	server := startRESPTestServer(t, nil, respTestRedis)
	bus := newRedisEventBus(config.RedisConfig{URL: "redis://" + server.addr})
	t.Cleanup(func() { _ = bus.Close() })

	var wg sync.WaitGroup
	errs := make(chan error, 5)
	for _, ch := range []string{ChannelAdmin, ChannelAdmin, ChannelAdmin, ChannelCatalog, ChannelCatalog} {
		wg.Go(func() {
			errs <- bus.Subscribe(t.Context(), ch, func(Event) {})
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent subscribe: %v", err)
		}
	}

	if got := server.totalConnections(); got != 2 {
		t.Fatalf("server accepted %d connections for 5 subscriptions across 2 channels, want 2", got)
	}
	if got := server.count("SUBSCRIBE " + ChannelAdmin); got != 1 {
		t.Fatalf("SUBSCRIBE %s sent %d times, want 1", ChannelAdmin, got)
	}
	if got := server.count("SUBSCRIBE " + ChannelCatalog); got != 1 {
		t.Fatalf("SUBSCRIBE %s sent %d times, want 1", ChannelCatalog, got)
	}
}

func TestRedisEventBusFansOutWithHandlerIsolation(t *testing.T) {
	mr := miniredis.RunT(t)
	bus := newRedisEventBus(config.RedisConfig{URL: "redis://" + mr.Addr()})
	t.Cleanup(func() { _ = bus.Close() })

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	// Handler 1 intentionally blocks until released; handler 2 on the same
	// channel must still receive the event without waiting on handler 1.
	blockSlow := make(chan struct{})
	slowStarted := make(chan Event, 1)
	fastGot := make(chan Event, 2)
	catalogGot := make(chan Event, 1)

	if err := bus.Subscribe(ctx, ChannelAdmin, func(e Event) {
		slowStarted <- e
		<-blockSlow
	}); err != nil {
		t.Fatalf("subscribe slow admin handler: %v", err)
	}
	if err := bus.Subscribe(ctx, ChannelAdmin, func(e Event) {
		fastGot <- e
	}); err != nil {
		t.Fatalf("subscribe fast admin handler: %v", err)
	}
	if err := bus.Subscribe(ctx, ChannelCatalog, func(e Event) {
		catalogGot <- e
	}); err != nil {
		t.Fatalf("subscribe catalog handler: %v", err)
	}
	t.Cleanup(func() { close(blockSlow) })

	wantAdmin := Event{Type: EventSettingsChanged, Payload: "settings-v2"}
	wantCatalog := Event{Type: EventScanComplete, Payload: "lib-1"}
	if err := bus.Publish(ctx, ChannelAdmin, wantAdmin); err != nil {
		t.Fatalf("publish admin: %v", err)
	}
	if err := bus.Publish(ctx, ChannelCatalog, wantCatalog); err != nil {
		t.Fatalf("publish catalog: %v", err)
	}

	select {
	case got := <-slowStarted:
		if got != wantAdmin {
			t.Fatalf("slow admin handler got %+v, want %+v", got, wantAdmin)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for slow admin handler")
	}
	select {
	case got := <-fastGot:
		if got != wantAdmin {
			t.Fatalf("fast admin handler got %+v, want %+v", got, wantAdmin)
		}
	case <-ctx.Done():
		t.Fatal("fast admin handler was blocked by slow admin handler")
	}
	select {
	case got := <-catalogGot:
		if got != wantCatalog {
			t.Fatalf("catalog handler got %+v, want %+v", got, wantCatalog)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for catalog handler")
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
