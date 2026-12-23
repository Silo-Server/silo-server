package metadata

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strconv"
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

// storedLinkResolver is an artwork resolver whose every link expires at one
// fixed time, as the issuer reports it.
type storedLinkResolver struct{ expiry time.Time }

func (r storedLinkResolver) ResolveURLs(_ context.Context, keys []string) map[string]catalog.ResolvedImageURL {
	out := make(map[string]catalog.ResolvedImageURL, len(keys))
	for _, key := range keys {
		expiry := r.expiry
		out[key] = catalog.ResolvedImageURL{URL: "https://store.test/" + key, ExpiresAt: &expiry, Key: key, Exact: true, LinkExpiresAt: expiry}
	}
	return out
}

// publishedKeys answers the publication lookup from a fixed table.
type publishedKeys map[string][]string

func (p publishedKeys) ArtworkAvailability(_ context.Context, originals []string) (map[string]ArtworkAvailability, error) {
	out := make(map[string]ArtworkAvailability, len(originals))
	for _, original := range originals {
		if keys, ok := p[original]; ok {
			out[original] = ArtworkAvailability{Published: keys}
		}
	}
	return out, nil
}

// The stored-art resolver names the key it served and whether that is the rung
// the request mapped to, and keeps the issuer's link expiry apart from the
// bound its own cache puts on ExpiresAt.
func TestResolveStoredBatchReportsServedKey(t *testing.T) {
	const (
		revWithLarge    = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
		revWithoutLarge = "fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"
	)
	posterKey := func(variant, revision string) string {
		return "tmdb/movies/550/poster/" + variant + "." + revision + ".webp"
	}
	linkExpiry := time.Now().Add(76 * time.Hour)
	resolver := NewPluginImageResolver()
	defer resolver.Close()
	resolver.SetArtworkResolver(storedLinkResolver{expiry: linkExpiry})
	// The first revision published the large rung; the second was cached before
	// a ladder change added it.
	resolver.SetArtworkAvailabilityReader(publishedKeys{
		posterKey("original", revWithLarge):    {posterKey("original", revWithLarge), posterKey("w1000", revWithLarge), posterKey("w500", revWithLarge), posterKey("w300", revWithLarge)},
		posterKey("original", revWithoutLarge): {posterKey("original", revWithoutLarge), posterKey("w500", revWithoutLarge), posterKey("w300", revWithoutLarge)},
	})

	for name, tc := range map[string]struct {
		requested string
		wantKey   string
		wantExact bool
	}{
		"published rung":  {posterKey("w1000", revWithLarge), posterKey("w1000", revWithLarge), true},
		"ladder fallback": {posterKey("w1000", revWithoutLarge), posterKey("w500", revWithoutLarge), false},
	} {
		t.Run(name, func(t *testing.T) {
			got := resolver.ResolveImageURLsWithExpiry(t.Context(), []string{tc.requested}, "")[tc.requested]
			if got.URL == "" {
				t.Fatalf("no URL for %s", tc.requested)
			}
			if got.Key != tc.wantKey {
				t.Errorf("Key = %q, want %q", got.Key, tc.wantKey)
			}
			if got.Exact != tc.wantExact {
				t.Errorf("Exact = %v, want %v", got.Exact, tc.wantExact)
			}
			if !got.LinkExpiresAt.Equal(linkExpiry) {
				t.Errorf("LinkExpiresAt = %s, want the issuer's %s", got.LinkExpiresAt, linkExpiry)
			}
			bound := time.Now().Add(5*time.Minute + resolvedURLCacheSafetyMargin)
			if got.ExpiresAt == nil || got.ExpiresAt.After(bound) {
				t.Errorf("ExpiresAt = %v, want no later than %s", got.ExpiresAt, bound)
			}
		})
	}
}

func TestPluginImageResolverCoalescesConcurrentBatchMisses(t *testing.T) {
	expiresAt := time.Now().Add(time.Hour)
	source := &fakeExpiringImageSource{expiresAt: &expiresAt, delay: 50 * time.Millisecond}
	resolver := NewPluginImageResolver()
	defer resolver.Close()
	resolver.ReplaceSources([]PluginImageResolverSourceRegistration{{Scheme: "plug", Source: source}})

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

// A plugin call that was in flight when the sources changed must not put its
// URL back into the cache the change just cleared, and lookups after the
// change must not wait on it.
func TestPluginImageResolverReplacementDoesNotCacheOldFlight(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		oldSource := &blockingImageSource{release: make(chan struct{})}
		resolver := NewPluginImageResolver()
		defer resolver.Close()
		resolver.ReplaceSources([]PluginImageResolverSourceRegistration{{Scheme: "plug", Source: oldSource}})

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

// A failing lower-priority source leaves the preferred source's URLs from the
// same batch cached; only the URLs found after the failure are asked again.
func TestPluginImageResolverCachesURLsResolvedBeforeFailure(t *testing.T) {
	preferred := &fakeExpiringImageSource{only: map[string]bool{"a.jpg": true}}
	failing := &fakeExpiringImageSource{err: errors.New("plugin unavailable")}
	fallback := &fakeExpiringImageSource{}
	resolver := NewPluginImageResolver()
	defer resolver.Close()
	resolver.ReplaceSources([]PluginImageResolverSourceRegistration{
		{Scheme: "plug", Source: preferred, Kind: PluginImageResolverSourceExplicit, Priority: 10},
		{Scheme: "plug", Source: failing, Kind: PluginImageResolverSourceExplicit, Priority: 5},
		{Scheme: "plug", Source: fallback, Kind: PluginImageResolverSourceExplicit, Priority: 1},
	})

	got := resolver.ResolveImageURLsWithExpiry(t.Context(), []string{"plug://a.jpg", "plug://b.jpg"}, "card")
	if got["plug://a.jpg"].URL != "plugin:card:a.jpg" || got["plug://b.jpg"].URL != "plugin:card:b.jpg" {
		t.Fatalf("resolved URLs = %+v", got)
	}
	if url := resolver.ResolveImageURLWithExpiry(t.Context(), "plug://a.jpg", "card").URL; url != "plugin:card:a.jpg" {
		t.Fatalf("resolved a.jpg = %q", url)
	}
	if calls := preferred.calls.Load(); calls != 1 {
		t.Fatalf("preferred source calls after the cached lookup = %d, want 1", calls)
	}
	if url := resolver.ResolveImageURLWithExpiry(t.Context(), "plug://b.jpg", "card").URL; url != "plugin:card:b.jpg" {
		t.Fatalf("resolved b.jpg = %q", url)
	}
	if calls := preferred.calls.Load(); calls != 2 {
		t.Fatalf("preferred source calls after the uncached lookup = %d, want 2", calls)
	}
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
