package metadata

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"

	"google.golang.org/grpc/status"
)

type fakeExpiringImageSource struct {
	expiresAt *time.Time
	delay     time.Duration
	err       error
	calls     atomic.Int32
}

func (s *fakeExpiringImageSource) ResolveImageURL(ctx context.Context, path string, variant string) (string, error) {
	resolved, err := s.ResolveImageURLWithExpiry(ctx, path, variant)
	return resolved.URL, err
}

func (s *fakeExpiringImageSource) ResolveImageURLWithExpiry(ctx context.Context, path string, variant string) (catalog.ResolvedImageURL, error) {
	resolved, err := s.ResolveImageURLsWithExpiry(ctx, []string{path}, variant)
	if err != nil {
		return catalog.ResolvedImageURL{}, err
	}
	return resolved[path], nil
}

func (s *fakeExpiringImageSource) ResolveImageURLs(ctx context.Context, paths []string, variant string) (map[string]string, error) {
	resolved, err := s.ResolveImageURLsWithExpiry(ctx, paths, variant)
	if err != nil {
		return nil, err
	}
	urls := make(map[string]string, len(resolved))
	for path, value := range resolved {
		urls[path] = value.URL
	}
	return urls, nil
}

func (s *fakeExpiringImageSource) ResolveImageURLsWithExpiry(ctx context.Context, paths []string, variant string) (map[string]catalog.ResolvedImageURL, error) {
	s.calls.Add(1)
	if s.err != nil {
		return nil, s.err
	}
	if s.delay > 0 {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(s.delay):
		}
	}
	resolved := make(map[string]catalog.ResolvedImageURL, len(paths))
	for _, path := range paths {
		resolved[path] = catalog.ResolvedImageURL{
			URL:       "plugin:" + variant + ":" + path,
			ExpiresAt: s.expiresAt,
		}
	}
	return resolved, nil
}

// A resolved URL is reused until shortly before its own expiry, or for the
// default window when the plugin gives none. A failed resolve is retried on
// the next call.
func TestPluginImageResolverCacheLifetime(t *testing.T) {
	resolveTwice := func(t *testing.T, source *fakeExpiringImageSource, wait time.Duration) int32 {
		t.Helper()
		resolver := NewPluginImageResolver()
		defer resolver.Close()
		resolver.RegisterSource("plug", source)
		got := resolver.ResolveImageURLWithExpiry(t.Context(), "plug://poster.jpg", "featured")
		if source.err == nil && got.URL != "plugin:featured:poster.jpg" {
			t.Fatalf("resolved URL = %q", got.URL)
		}
		time.Sleep(wait) //nolint:forbidigo // synctest fake clock: sleeping advances time; nothing waits on the real clock.
		_ = resolver.ResolveImageURLWithExpiry(t.Context(), "plug://poster.jpg", "featured")
		return source.calls.Load()
	}
	tests := []struct {
		name      string
		expiresIn time.Duration // 0: no expiry
		err       error
		wait      time.Duration
		wantCalls int32
	}{
		{name: "no expiry reused within the default window", wait: defaultResolvedURLCacheTTL - time.Second, wantCalls: 1},
		{name: "no expiry resolved again after the default window", wait: defaultResolvedURLCacheTTL + time.Second, wantCalls: 2},
		{name: "long expiry outlives the default window", expiresIn: time.Hour, wait: defaultResolvedURLCacheTTL + time.Second, wantCalls: 1},
		{name: "short expiry ends before the default window", expiresIn: resolvedURLCacheSafetyMargin + 2*time.Minute, wait: 2*time.Minute + time.Second, wantCalls: 2},
		{name: "expiry inside the safety margin is not cached", expiresIn: time.Minute, wantCalls: 2},
		{name: "failure is not cached", err: errors.New("plugin unavailable"), wantCalls: 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				source := &fakeExpiringImageSource{err: tt.err}
				if tt.expiresIn > 0 {
					expiresAt := time.Now().Add(tt.expiresIn)
					source.expiresAt = &expiresAt
				}
				if calls := resolveTwice(t, source, tt.wait); calls != tt.wantCalls {
					t.Fatalf("plugin calls = %d, want %d", calls, tt.wantCalls)
				}
			})
		})
	}
}

func TestPluginImageResolverCoalescesConcurrentBatchMisses(t *testing.T) {
	expiresAt := time.Now().Add(time.Hour)
	source := &fakeExpiringImageSource{expiresAt: &expiresAt, delay: 50 * time.Millisecond}
	resolver := NewPluginImageResolver()
	defer resolver.Close()
	resolver.RegisterSource("plug", source)

	const workers = 24
	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := range workers {
		go func(i int) {
			defer wg.Done()
			<-start
			resolved := resolver.ResolveImageURLsWithExpiry(context.Background(), []string{"plug://a.jpg", "plug://b.jpg"}, "featured")
			if got := resolved["plug://a.jpg"].URL; got != "plugin:featured:a.jpg" {
				t.Errorf("worker %d resolved a.jpg = %q", i, got)
			}
		}(i)
	}
	close(start)
	wg.Wait()

	if calls := source.calls.Load(); calls != 1 {
		t.Fatalf("plugin calls = %d, want 1", calls)
	}
}

// blockingImageSource answers once released and fails, as a gRPC plugin does,
// when its context ends first.
type blockingImageSource struct {
	release chan struct{}
	calls   atomic.Int32
}

func (s *blockingImageSource) ResolveImageURL(ctx context.Context, path string, variant string) (string, error) {
	resolved, err := s.ResolveImageURLs(ctx, []string{path}, variant)
	return resolved[path], err
}

func (s *blockingImageSource) ResolveImageURLs(ctx context.Context, paths []string, _ string) (map[string]string, error) {
	s.calls.Add(1)
	select {
	case <-ctx.Done():
		return nil, status.FromContextError(ctx.Err()).Err()
	case <-s.release:
	}
	resolved := make(map[string]string, len(paths))
	for _, path := range paths {
		resolved[path] = "resolved:" + path
	}
	return resolved, nil
}

// Callers asking for the same batch share one plugin call. The request that
// started it leaving must not empty the batch for the others.
func TestPluginImageResolverFollowerSurvivesLeaderCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		source := &blockingImageSource{release: make(chan struct{})}
		resolver := NewPluginImageResolver()
		defer resolver.Close()
		resolver.RegisterSource("plug", source)
		paths := []string{"plug://a.jpg", "plug://b.jpg"}

		leaderCtx, cancelLeader := context.WithCancel(t.Context())
		leaderDone := make(chan struct{})
		go func() {
			defer close(leaderDone)
			resolver.ResolveImageURLsWithExpiry(leaderCtx, paths, "card")
		}()
		synctest.Wait() // the leader's plugin call is in flight
		var followed map[string]catalog.ResolvedImageURL
		followerDone := make(chan struct{})
		go func() {
			defer close(followerDone)
			followed = resolver.ResolveImageURLsWithExpiry(t.Context(), paths, "card")
		}()
		synctest.Wait() // the follower is waiting on the same call
		cancelLeader()
		<-leaderDone
		close(source.release)
		<-followerDone

		for _, path := range paths {
			if got := followed[path].URL; got != "resolved:"+path[len("plug://"):] {
				t.Errorf("follower resolved %s = %q after the leader left", path, got)
			}
		}
		if calls := source.calls.Load(); calls != 1 {
			t.Fatalf("plugin calls = %d, want 1 shared call", calls)
		}
	})
}

// A plugin call that was in flight when the sources changed must not put its
// URL back into the cache the change just cleared, and lookups after the
// change must not wait on it.
func TestPluginImageResolverReplacementDoesNotCacheOldFlight(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		oldSource := &blockingImageSource{release: make(chan struct{})}
		resolver := NewPluginImageResolver()
		defer resolver.Close()
		resolver.RegisterSource("plug", oldSource)

		var oldResult catalog.ResolvedImageURL
		done := make(chan struct{})
		go func() {
			defer close(done)
			oldResult = resolver.ResolveImageURLWithExpiry(t.Context(), "plug://a.jpg", "card")
		}()
		synctest.Wait() // the old source's plugin call is in flight

		newSource := &fakeExpiringImageSource{}
		resolver.ReplaceSources([]PluginImageResolverSourceRegistration{{Scheme: "plug", Source: newSource}})
		// The old call is still blocked; this lookup must not join it.
		if got := resolver.ResolveImageURLWithExpiry(t.Context(), "plug://a.jpg", "card"); got.URL != "plugin:card:a.jpg" {
			t.Fatalf("resolved URL while the old call is blocked = %q", got.URL)
		}
		close(oldSource.release)
		<-done
		if oldResult.URL != "resolved:a.jpg" {
			t.Fatalf("old flight resolved URL = %q", oldResult.URL)
		}

		got := resolver.ResolveImageURLWithExpiry(t.Context(), "plug://a.jpg", "card")
		if got.URL != "plugin:card:a.jpg" {
			t.Errorf("resolved URL after the old call finished = %q", got.URL)
		}
		if calls := newSource.calls.Load(); calls != 1 {
			t.Fatalf("new source calls = %d, want 1", calls)
		}
	})
}

// A fallback URL served while the preferred source fails is not cached, so
// the preferred source is asked again on the next lookup.
func TestPluginImageResolverDoesNotCacheFallbackAfterFailure(t *testing.T) {
	preferred := &fakeExpiringImageSource{err: errors.New("plugin unavailable")}
	fallback := &fakeExpiringImageSource{}
	resolver := NewPluginImageResolver()
	defer resolver.Close()
	resolver.ReplaceSources([]PluginImageResolverSourceRegistration{
		{Scheme: "plug", Source: preferred, Kind: PluginImageResolverSourceExplicit, Priority: 10},
		{Scheme: "plug", Source: fallback, Kind: PluginImageResolverSourceExplicit, Priority: 1},
	})

	for range 2 {
		if got := resolver.ResolveImageURLWithExpiry(t.Context(), "plug://a.jpg", "card"); got.URL != "plugin:card:a.jpg" {
			t.Fatalf("resolved URL = %q", got.URL)
		}
	}
	if calls := preferred.calls.Load(); calls != 2 {
		t.Fatalf("preferred source calls = %d, want 2", calls)
	}
}
