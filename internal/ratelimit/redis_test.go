package ratelimit

import (
	"context"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/Silo-Server/silo-server/internal/cache"
	"github.com/Silo-Server/silo-server/internal/config"
)

// commandHook counts the commands a client starts, each once however many
// times go-redis retries it. With answer set, it answers them in place of a
// server.
type commandHook struct {
	started atomic.Int64
	answer  func(redis.Cmder) error
}

func (h *commandHook) DialHook(next redis.DialHook) redis.DialHook { return next }

func (h *commandHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		h.started.Add(1)
		if h.answer != nil {
			return h.answer(cmd)
		}
		return next(ctx, cmd)
	}
}

func (h *commandHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}

// hookedRedisLimiter returns a limiter on a client built the way the server
// builds the rate limiter's, for a Redis at addr, with a short call timeout
// so tests do not wait out the real one.
func hookedRedisLimiter(t *testing.T, addr string, hook *commandHook) *RedisLimiter {
	t.Helper()
	client, err := cache.NewDeadlineRedisClientForRole(config.RedisConfig{URL: "redis://" + addr}, "tasks")
	if err != nil {
		t.Fatalf("redis client: %v", err)
	}
	t.Cleanup(func() { _ = cache.CloseRedisClient(client) })
	client.AddHook(hook)
	rl := NewRedisLimiter(client)
	rl.callTimeout = 100 * time.Millisecond
	return rl
}

// refusingRedisAddr returns a local address nothing listens on.
func refusingRedisAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

// silentRedisAddr returns a local address that accepts connections and never
// answers, like a Redis that stopped responding without closing them.
func silentRedisAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	var (
		mu    sync.Mutex
		conns []net.Conn
	)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns = append(conns, conn)
			mu.Unlock()
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		mu.Lock()
		defer mu.Unlock()
		for _, conn := range conns {
			_ = conn.Close()
		}
	})
	return ln.Addr().String()
}

// A Redis outage must neither delay requests nor switch limits off: the first
// check gives up on Redis within its timeout, and the checks after it skip
// Redis and count on this node.
func TestRedisLimiterCountsLocallyWhileRedisIsDown(t *testing.T) {
	rate := Rate{RequestsPerSecond: 10, RequestsPerMinute: 600, Burst: 10}
	for _, tt := range []struct {
		name string
		addr func(*testing.T) string
	}{
		{name: "connection refused", addr: refusingRedisAddr},
		{name: "no answer", addr: silentRedisAddr},
	} {
		t.Run(tt.name, func(t *testing.T) {
			commands := &commandHook{}
			rl := hookedRedisLimiter(t, tt.addr(t), commands)

			start := time.Now()
			first := rl.Allow(t.Context(), "ip:192.0.2.1", rate)
			elapsed := time.Since(start)
			t.Logf("first check: %s", elapsed)
			if !first.Allowed {
				t.Fatalf("first check = %+v, want allowed", first)
			}
			// Unbounded, a check waits out go-redis's retries: about 2 s.
			if elapsed >= time.Second {
				t.Fatalf("first check took %s, want it to give up on Redis within its timeout", elapsed)
			}
			sent := commands.started.Load()
			if sent == 0 {
				t.Fatal("first check never tried Redis")
			}

			// The request's other checks, and the requests after it, skip Redis.
			start = time.Now()
			for _, key := range []string{"key:1", "account:1", "global", "ip:192.0.2.2"} {
				if got := rl.Allow(t.Context(), key, rate); !got.Allowed {
					t.Fatalf("check %s during the pause = %+v, want allowed", key, got)
				}
			}
			t.Logf("four checks during the pause: %s", time.Since(start))

			// The limit still holds on this node.
			refused := false
			for i := 0; i < 2*rate.Burst && !refused; i++ {
				refused = !rl.Allow(t.Context(), "ip:192.0.2.1", rate).Allowed
			}
			if !refused {
				t.Fatalf("%d checks on one key during the pause were all allowed, want the burst of %d enforced", 2*rate.Burst, rate.Burst)
			}
			if got := commands.started.Load(); got != sent {
				t.Fatalf("checks during the pause sent %d commands to Redis, want none", got-sent)
			}
		})
	}
}

// A caller that gives up says nothing about Redis, so it must not pause the
// limiter; otherwise a client that drops its requests could keep rate
// limiting off.
func TestRedisLimiterCanceledCallerDoesNotPause(t *testing.T) {
	rate := Rate{RequestsPerSecond: 10, RequestsPerMinute: 600, Burst: 10}
	commands := &commandHook{}
	rl := hookedRedisLimiter(t, refusingRedisAddr(t), commands)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if got := rl.Allow(ctx, "ip:192.0.2.1", rate); !got.Allowed {
		t.Fatalf("canceled check = %+v, want allowed", got)
	}
	sent := commands.started.Load()
	rl.Allow(t.Context(), "ip:192.0.2.1", rate)
	if commands.started.Load() == sent {
		t.Fatal("a canceled caller paused the limiter")
	}
}
