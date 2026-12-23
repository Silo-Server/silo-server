package metadata

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strconv"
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
	// only, when set, limits the paths the source resolves.
	only map[string]bool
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
		if s.only != nil && !s.only[path] {
			continue
		}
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
		resolver.ReplaceSources([]PluginImageResolverSourceRegistration{{Scheme: "plug", Source: source}})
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
		resolver.ReplaceSources([]PluginImageResolverSourceRegistration{{Scheme: "plug", Source: source}})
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

// windowEndLinks hands out a link that works until a fixed instant, as a
// versioned artwork link does: the end of its 72-hour window plus the 4-hour
// Grace. The link carries that instant, because the resolver replaces the
// ExpiresAt it returns with the memo's own bound.
type windowEndLinks struct {
	validUntil time.Time
	calls      atomic.Int32
}

func (l *windowEndLinks) ResolveURLs(_ context.Context, keys []string) map[string]catalog.ResolvedImageURL {
	n := l.calls.Add(1)
	out := make(map[string]catalog.ResolvedImageURL, len(keys))
	for _, key := range keys {
		expiresAt := l.validUntil
		out[key] = catalog.ResolvedImageURL{
			URL:       fmt.Sprintf("https://s3.test/%s?until=%d&call=%d", key, l.validUntil.Unix(), n),
			ExpiresAt: &expiresAt,
		}
	}
	return out
}

// A stored-art link stays in the resolver's memo for at most 5 minutes, so one
// handed out just after a 72-hour boundary can be the previous window's link,
// with at least 4 hours less the memo bound left.
func TestStoredArtworkMemoBoundsWindowOverlap(t *testing.T) {
	const key = "tmdb/movies/550/poster/w500.0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef.webp"
	synctest.Test(t, func(t *testing.T) {
		// A 72-hour boundary well after the bubble's start.
		boundary := time.Now().Truncate(72 * time.Hour).Add(2 * 72 * time.Hour)
		time.Sleep(time.Until(boundary) - 2*time.Minute) //nolint:forbidigo // Inside a synctest bubble this only advances the fake clock.

		links := &windowEndLinks{validUntil: boundary.Add(4 * time.Hour)}
		resolver := NewPluginImageResolver()
		defer resolver.Close()
		resolver.SetArtworkResolver(links)
		resolve := func() string {
			t.Helper()
			return resolver.ResolveImageURLWithExpiry(t.Context(), key, "card").URL
		}
		timeLeft := func(link string) time.Duration {
			t.Helper()
			parsed, err := url.Parse(link)
			if err != nil {
				t.Fatal(err)
			}
			until, err := strconv.ParseInt(parsed.Query().Get("until"), 10, 64)
			if err != nil {
				t.Fatal(err)
			}
			return time.Until(time.Unix(until, 0))
		}

		first := resolve()
		if links.calls.Load() != 1 {
			t.Fatalf("resolver calls after the first resolve = %d, want 1", links.calls.Load())
		}

		// Past the boundary and inside the memo: the same link, one minute of
		// the next window gone from a link that was minted for the last one.
		time.Sleep(4 * time.Minute) //nolint:forbidigo // Inside a synctest bubble this only advances the fake clock.
		if !time.Now().After(boundary) {
			t.Fatalf("clock %s is not past the boundary %s", time.Now(), boundary)
		}
		second := resolve()
		if second != first || links.calls.Load() != 1 {
			t.Fatalf("second resolve = %q after %d calls, want the memoized %q", second, links.calls.Load(), first)
		}
		if floor := 4*time.Hour - (5*time.Minute + resolvedURLCacheSafetyMargin); timeLeft(second) < floor {
			t.Fatalf("memoized link has %s left, want at least %s", timeLeft(second), floor)
		}

		// The memo holds for 5 minutes, so the next window's link comes soon.
		time.Sleep(2 * time.Minute) //nolint:forbidigo // Inside a synctest bubble this only advances the fake clock.
		if third := resolve(); third == first || links.calls.Load() != 2 {
			t.Fatalf("resolve after the memo expired = %q after %d calls, want a new link", third, links.calls.Load())
		}
	})
}
