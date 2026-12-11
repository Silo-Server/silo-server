package cache

import (
	"context"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/config"
)

// A publish to a Redis that accepts connections but stops answering, as a
// paused server does, returns when the caller's deadline passes rather than
// after the URL's long read timeout.
func TestEventBusPublishHonorsContextDeadline(t *testing.T) {
	unblock := make(chan struct{})
	server := startRESPTestServer(t, nil, func([]string) (string, bool) {
		<-unblock
		return "", false
	})
	// Registered after the server's own cleanup, so it runs first and lets
	// the server stop.
	t.Cleanup(func() { close(unblock) })

	bus := NewEventBus(config.RedisConfig{URL: "redis://" + server.addr + "/0?read_timeout=10m&write_timeout=10m"})
	t.Cleanup(func() { _ = bus.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- bus.Publish(ctx, ChannelCatalog, Event{Type: EventCatalogItemChanged, Payload: "x"}) }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("publish to a silent server succeeded")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("publish ignored its context deadline")
	}
}

// A deadline client lets a caller's context end a stalled socket read, for a
// single server and for a Sentinel master alike; the ordinary client keeps the
// URL's timeouts alone.
func TestDeadlineRedisClientHonorsContextDeadlines(t *testing.T) {
	for _, rawURL := range []string{
		"redis://127.0.0.1:6379/2?read_timeout=0",
		"redis://127.0.0.1:26379/2?master_name=mymaster",
	} {
		deadline, err := NewDeadlineRedisClientForRole(config.RedisConfig{URL: rawURL}, "api")
		if err != nil {
			t.Fatalf("%s: deadline client: %v", rawURL, err)
		}
		t.Cleanup(func() { _ = deadline.Close() })
		if !deadline.Options().ContextTimeoutEnabled {
			t.Errorf("%s: deadline client ignores context deadlines", rawURL)
		}

		ordinary, err := NewRedisClientForRole(config.RedisConfig{URL: rawURL}, "api")
		if err != nil {
			t.Fatalf("%s: ordinary client: %v", rawURL, err)
		}
		t.Cleanup(func() { _ = ordinary.Close() })
		if ordinary.Options().ContextTimeoutEnabled {
			t.Errorf("%s: ordinary client now honors context deadlines", rawURL)
		}
	}
}
