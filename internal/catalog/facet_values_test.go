package catalog

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

func listOf(n int) *facetValueList {
	values := make([]FacetValue, n)
	for i := range values {
		values[i] = FacetValue{Value: string(rune('a' + i)), Count: 1}
	}
	return newFacetValueList(values)
}

func staticLoad(l *facetValueList, calls *atomic.Int32) func(context.Context) (*facetValueList, error) {
	return func(context.Context) (*facetValueList, error) {
		calls.Add(1)
		return l, nil
	}
}

func TestFacetValueCacheKeySeparatesScopes(t *testing.T) {
	query := "SELECT name, n FROM x WHERE mi.media_folder_id = ANY($1)"
	a, okA := queryCacheKey(query, []any{[]int{1}})
	b, okB := queryCacheKey(query, []any{[]int{2}})
	a2, _ := queryCacheKey(query, []any{[]int{1}})
	other, _ := queryCacheKey(query+" AND TRUE", []any{[]int{1}})
	if !okA || !okB || a == b || a != a2 || a == other {
		t.Fatalf("keys: a=%x b=%x a2=%x other=%x", a, b, a2, other)
	}
	if _, ok := queryCacheKey(query, []any{make(chan int)}); ok {
		t.Fatal("an argument that cannot be encoded must make the scope uncacheable")
	}

	c := newFacetValueCache(time.Minute, 100)
	var calls atomic.Int32
	gotA, _ := c.get(t.Context(), a, staticLoad(listOf(1), &calls))
	gotB, _ := c.get(t.Context(), b, staticLoad(listOf(2), &calls))
	if calls.Load() != 2 || len(gotA.entries) != 1 || len(gotB.entries) != 2 {
		t.Fatalf("scopes shared a list: calls=%d a=%d b=%d", calls.Load(), len(gotA.entries), len(gotB.entries))
	}
}

func TestFacetValueCacheCallerCancelDoesNotStopTheBuild(t *testing.T) {
	c := newFacetValueCache(time.Minute, 100)
	var calls atomic.Int32
	entered := make(chan struct{})
	release := make(chan struct{})
	load := func(ctx context.Context) (*facetValueList, error) {
		calls.Add(1)
		close(entered)
		select {
		case <-release:
			return listOf(3), nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	callerCtx, cancel := context.WithCancel(t.Context())
	callerErr := make(chan error, 1)
	go func() {
		_, err := c.get(callerCtx, "k", load)
		callerErr <- err
	}()
	<-entered
	cancel()
	if err := <-callerErr; !errors.Is(err, context.Canceled) {
		t.Fatalf("caller err = %v, want context.Canceled", err)
	}
	// The next keystroke joins the build the canceled one started.
	next := make(chan *facetValueList, 1)
	go func() {
		l, err := c.get(t.Context(), "k", load)
		if err != nil {
			t.Error(err)
		}
		next <- l
	}()
	close(release)
	if l := <-next; l == nil || len(l.entries) != 3 || calls.Load() != 1 {
		t.Fatalf("next caller got %+v after %d loads, want the one full list", l, calls.Load())
	}
}

func TestFacetValueCachePanickingLoadFailsTheFlight(t *testing.T) {
	c := newFacetValueCache(time.Minute, 100)
	_, err := c.get(t.Context(), "k", func(context.Context) (*facetValueList, error) { panic("boom") })
	if err == nil || len(c.entries) != 0 || len(c.fills) != 0 {
		t.Fatalf("err = %v entries=%d fills=%d", err, len(c.entries), len(c.fills))
	}
	if l, err := c.get(t.Context(), "k", func(context.Context) (*facetValueList, error) { return listOf(2), nil }); err != nil || len(l.entries) != 2 {
		t.Fatalf("after a panic: list=%+v err=%v", l, err)
	}
}

// A list that is slow to build answers past its TTL while one build replaces
// it, also after a build fails, and callers wait again once it is too old. A quick list never answers
// past its TTL, so a small library's lists lag no longer than before.
func TestQueryCacheAnswersSlowListsWhileRefreshing(t *testing.T) {
	var clock atomic.Int64
	c := newQueryCache(time.Minute, 100, 1, time.Minute, func([]string) int { return 1 })
	c.staleFor, c.slowLoad = time.Hour, time.Second
	c.now = func() time.Time { return time.Unix(0, clock.Load()) }
	value := "old"
	load := func(took time.Duration) func(context.Context) ([]string, error) {
		return func(context.Context) ([]string, error) {
			clock.Add(int64(took))
			return []string{value}, nil
		}
	}
	get := func(key string, load func(context.Context) ([]string, error)) string {
		t.Helper()
		// Bounds a caller that waits for a refresh it should not wait for.
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		got, err := c.get(ctx, key, load)
		if err != nil {
			t.Fatal(err)
		}
		return got[0]
	}
	// settle returns once no refresh of the slow list runs.
	settle := func() {
		_, _, _ = c.flights.Do("slow", func() (any, error) { return nil, nil })
	}
	get("slow", load(time.Second))
	get("quick", load(time.Millisecond))
	value = "new"
	clock.Add(int64(2 * time.Minute))

	if got := get("quick", load(time.Millisecond)); got != "new" {
		t.Fatalf("expired quick list = %q, want new", got)
	}
	failures := 0
	failing := func(context.Context) ([]string, error) { failures++; return nil, errors.New("database down") }
	for range 3 {
		if got := get("slow", failing); got != "old" {
			t.Fatalf("slow list after a failed refresh = %q, want old", got)
		}
		settle()
	}
	if failures != 1 {
		t.Fatalf("refreshed %d times in one minute after a failure, want 1", failures)
	}
	// The pause after a failure does not let an old list answer where it may not.
	c.allowStale = func(context.Context) bool { return false }
	if got := get("slow", load(time.Second)); got != "new" {
		t.Fatalf("slow list that may not answer late = %q, want new", got)
	}
	c.allowStale = nil
	// A failed refresh is tried again once the pause is over.
	value = "newer"
	clock.Add(int64(2 * time.Minute))
	get("slow", failing)
	settle()
	clock.Add(int64(2 * time.Minute))
	release := make(chan struct{})
	refresh := func(ctx context.Context) ([]string, error) {
		<-release
		return load(time.Second)(ctx)
	}
	for range 2 {
		if got := get("slow", refresh); got != "new" {
			t.Fatalf("slow list during its refresh = %q, want new", got)
		}
	}
	close(release)
	settle()
	if got := get("slow", load(time.Second)); got != "newer" {
		t.Fatalf("slow list after its refresh = %q, want newer", got)
	}
	value = "newest"
	clock.Add(int64(2 * time.Hour))
	if got := get("slow", load(time.Second)); got != "newest" {
		t.Fatalf("slow list past staleFor = %q, want newest", got)
	}
}
