package cache

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/config"
)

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

func TestRedisEventBusPublishHonorsContextDeadlineOnStalledTransport(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	accepted := make(chan net.Conn, 4)
	go func() {
		for {
			conn, acceptErr := ln.Accept()
			if acceptErr != nil {
				return
			}
			accepted <- conn
		}
	}()
	t.Cleanup(func() {
		for {
			select {
			case conn := <-accepted:
				_ = conn.Close()
			default:
				return
			}
		}
	})

	bus := newRedisEventBus(config.RedisConfig{
		URL: "redis://" + ln.Addr().String() + "/0?read_timeout=10s&write_timeout=10s",
	})
	t.Cleanup(func() { _ = bus.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()

	start := time.Now()
	err = bus.Publish(ctx, ChannelCatalog, Event{Type: EventCatalogItemChanged, Payload: "movie-c"})
	elapsed := time.Since(start)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Publish() error = %v, want context.DeadlineExceeded", err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("Publish() took %v on stalled transport, want caller context deadline (~150ms) honored", elapsed)
	}
}
