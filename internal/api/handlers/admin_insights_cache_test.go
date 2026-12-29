package handlers

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Silo-Server/silo-server/internal/cache"
)

// insightsTestEventBus dispatches published events to handlers subscribed to
// the matching channel, standing in for Redis pub/sub in unit tests.
type insightsTestEventBus struct {
	mu       sync.Mutex
	handlers map[string][]cache.EventHandler
}

func (b *insightsTestEventBus) Publish(_ context.Context, channel string, event cache.Event) error {
	b.mu.Lock()
	handlers := slices.Clone(b.handlers[channel])
	b.mu.Unlock()
	for _, handler := range handlers {
		handler(event)
	}
	return nil
}

func (b *insightsTestEventBus) Subscribe(_ context.Context, channel string, handler cache.EventHandler) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.handlers == nil {
		b.handlers = make(map[string][]cache.EventHandler)
	}
	b.handlers[channel] = append(b.handlers[channel], handler)
	return nil
}

func (b *insightsTestEventBus) Close() error { return nil }

// TestAdminInsightsFillStartedBeforeAnEvent pins what a fill in flight does
// when an event arrives: after a playback event it still publishes, being
// newer than what it replaces; after an admin change it publishes nothing, so
// the next read shows the change.
func TestAdminInsightsFillStartedBeforeAnEvent(t *testing.T) {
	for _, tc := range []struct {
		name        string
		channel     string
		event       cache.Event
		wantPublish bool
	}{
		{"playback", cache.ChannelPlayback, cache.Event{Type: cache.EventPlaybackSessionsChanged}, true},
		{"admin", cache.ChannelAdmin, cache.Event{Type: cache.EventUserDeleted, Payload: "42"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				bus := &insightsTestEventBus{}
				p, err := NewAdminInsightsProvider(t.Context(), nil, bus)
				if err != nil {
					t.Fatal(err)
				}
				defer p.Close()
				release := make(chan struct{})
				done := make(chan error, 1)
				go func() {
					_, err := cachedInsightsRead(t.Context(), p, "k", func(context.Context) (int, error) {
						<-release
						return 1, nil
					})
					done <- err
				}()
				synctest.Wait()
				if err := bus.Publish(t.Context(), tc.channel, tc.event); err != nil {
					t.Fatal(err)
				}
				close(release)
				if err := <-done; err != nil {
					t.Fatal(err)
				}
				p.mu.Lock()
				_, published := p.entries["k"]
				p.mu.Unlock()
				if published != tc.wantPublish {
					t.Fatalf("published = %v, want %v", published, tc.wantPublish)
				}
			})
		})
	}
}

// insightsCacheHarness is a running provider whose one key, "k", loads the
// next value sent on release, counting loads.
type insightsCacheHarness struct {
	p       *AdminInsightsProvider
	loads   atomic.Int32
	release chan int
}

func newInsightsCacheHarness(t *testing.T) *insightsCacheHarness {
	t.Helper()
	p, err := NewAdminInsightsProvider(t.Context(), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	return &insightsCacheHarness{p: p, release: make(chan int)}
}

func (h *insightsCacheHarness) load(ctx context.Context) (*int, error) {
	h.loads.Add(1)
	select {
	case v := <-h.release:
		return &v, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (h *insightsCacheHarness) read(t *testing.T) int {
	t.Helper()
	v, err := cachedInsightsRead(t.Context(), h.p, "k", h.load)
	if err != nil {
		t.Errorf("read: %v", err)
		return 0
	}
	return *v
}

// readNow reads the key, which must be served without waiting on a load.
func (h *insightsCacheHarness) readNow(t *testing.T) int {
	t.Helper()
	got := make(chan int, 1)
	go func() { got <- h.read(t) }()
	synctest.Wait()
	select {
	case v := <-got:
		return v
	default:
		t.Fatal("read waited on a load instead of serving the cached entry")
		return 0
	}
}

// fill reads the key while it loads value: the read must wait for it.
func (h *insightsCacheHarness) fill(t *testing.T, value int) {
	t.Helper()
	got := make(chan int, 1)
	go func() { got <- h.read(t) }()
	synctest.Wait()
	h.release <- value
	if v := <-got; v != value {
		t.Fatalf("read = %d, want %d", v, value)
	}
}

// TestAdminInsightsServesStaleWhileRefreshing pins the contract that keeps a
// busy server's tabs instant: a stale entry is served at once and refreshed
// in the background, no more often than insightsRefreshInterval; after
// Invalidate the next read waits for fresh data.
func TestAdminInsightsServesStaleWhileRefreshing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newInsightsCacheHarness(t)
		h.fill(t, 1) // a miss waits for its fill

		// Stale by an event, but refreshed too recently: served, no refresh.
		h.p.markStale()
		if v := h.readNow(t); v != 1 || h.loads.Load() != 1 {
			t.Fatalf("read = %d with %d loads, want the cached 1 and no refresh", v, h.loads.Load())
		}

		// Past the refresh interval: served at once, refreshed behind it.
		time.Sleep(insightsRefreshInterval(0)) //nolint:forbidigo // synctest fake clock: sleeping advances time; nothing waits on the real clock.
		if v := h.readNow(t); v != 1 || h.loads.Load() != 2 {
			t.Fatalf("read = %d with %d loads, want the cached 1 and one refresh", v, h.loads.Load())
		}
		h.release <- 2
		synctest.Wait()
		if v := h.readNow(t); v != 2 {
			t.Fatalf("read after refresh = %d, want 2", v)
		}

		// Invalidate (an admin change, the Refresh button) drops the entry,
		// so the next read waits for fresh data even though it was fresh.
		h.p.Invalidate()
		h.fill(t, 3)
	})
}

// TestCachedInsightsReadCancelsAFillNobodyWaitsFor pins that a shared fill
// stops once every request waiting on it has left, and keeps running while
// one still waits. An abandoned fill would otherwise hold a read-gate slot,
// or its place in the queue for one, for the full read timeout.
func TestCachedInsightsReadCancelsAFillNobodyWaitsFor(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := &AdminInsightsProvider{}

		fillErr := make(chan error, 1)
		load := func(ctx context.Context) (*int, error) {
			<-ctx.Done()
			fillErr <- ctx.Err()
			return nil, ctx.Err()
		}

		// Two requests share one fill; the first leaves while the second waits.
		leaving, leave := context.WithCancel(context.Background())
		staying, stay := context.WithCancel(context.Background())
		defer stay()
		first := make(chan error, 1)
		go func() { _, err := cachedInsightsRead(leaving, p, "k", load); first <- err }()
		synctest.Wait()
		second := make(chan error, 1)
		go func() {
			_, err := cachedInsightsRead(staying, p, "k", func(context.Context) (*int, error) {
				t.Error("second request started its own fill instead of joining the first")
				return nil, nil
			})
			second <- err
		}()
		synctest.Wait()

		leave()
		if err := <-first; !errors.Is(err, context.Canceled) {
			t.Fatalf("first request: err = %v, want context.Canceled", err)
		}
		synctest.Wait()
		select {
		case err := <-fillErr:
			t.Fatalf("fill ended (%v) while a request still waited on it", err)
		default:
		}

		// The last waiter leaving cancels the fill.
		stay()
		if err := <-second; !errors.Is(err, context.Canceled) {
			t.Fatalf("second request: err = %v, want context.Canceled", err)
		}
		synctest.Wait()
		select {
		case err := <-fillErr:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("fill ended with %v, want its context canceled", err)
			}
		default:
			t.Fatal("fill kept running after every waiter left")
		}
		if _, ok := p.entries["k"]; ok {
			t.Fatal("canceled fill published a cache entry")
		}
	})
}
