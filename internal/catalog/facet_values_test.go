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
