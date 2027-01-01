package catalog

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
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

// An expired list waits for its refresh, and the old list answers only when
// that takes too long or fails, for as long as staleFor allows.
func TestTechnicalFacetCacheRefreshesExpiredLists(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pass := time.Sleep //nolint:forbidigo // synctest's clock: no real time passes
		c := newTechnicalFacetCache()
		var loads atomic.Int32
		// open asks for the list, whose load takes took and gives value or, for
		// an empty value, an error.
		open := func(ctx context.Context, value string, took time.Duration) (string, time.Duration, error) {
			started := time.Now()
			got, err := c.get(ctx, "k", func(context.Context) ([]string, error) {
				loads.Add(1)
				pass(took)
				if value == "" {
					return nil, errors.New("database down")
				}
				if value == "none" {
					return nil, nil
				}
				return []string{value}, nil
			})
			if err != nil || len(got) == 0 {
				return "none", time.Since(started), err
			}
			return got[0], time.Since(started), nil
		}
		want := func(step, value string, took time.Duration, wantValue string, wantWait time.Duration) {
			t.Helper()
			got, waited, err := open(t.Context(), value, took)
			if err != nil || got != wantValue || waited != wantWait {
				t.Fatalf("%s: got %q after %v, err %v; want %q after %v", step, got, waited, err, wantValue, wantWait)
			}
		}
		const quick, slow = 400 * time.Millisecond, 3 * time.Second
		expire := func() { pass(technicalFacetCacheTTL + slow) }

		want("empty cache", "a", slow, "a", slow)
		expire()
		want("quick refresh", "b", quick, "b", quick)
		expire()
		want("slow refresh", "c", slow, "b", time.Second)
		pass(slow)
		want("after the slow refresh", "unused", slow, "c", 0)

		expire()
		ctx, cancel := context.WithTimeout(t.Context(), quick)
		defer cancel()
		if _, waited, err := open(ctx, "d", slow); !errors.Is(err, context.DeadlineExceeded) || waited != quick {
			t.Fatalf("canceled caller: err %v after %v, want its own deadline after %v", err, waited, quick)
		}
		pass(slow)

		expire()
		loads.Store(0)
		want("slow failure", "", slow, "d", time.Second)
		pass(slow)
		want("just after a failure", "", slow, "d", 0)
		if n := loads.Load(); n != 1 {
			t.Fatalf("loaded %d times within a minute of a failure, want 1", n)
		}
		pass(time.Minute)
		want("quick failure", "", quick, "d", quick)
		pass(time.Minute)
		want("recovered", "e", quick, "e", quick)

		pass(technicalFacetCacheTTL + technicalFacetStaleFor - slow)
		want("almost too old", "f", slow, "e", time.Second)
		pass(slow + technicalFacetCacheTTL + technicalFacetStaleFor)
		want("too old", "g", slow, "g", slow)

		// A library that was empty at the last look may have filled up.
		expire()
		want("emptied", "none", quick, "none", quick)
		expire()
		want("after an empty list", "h", slow, "h", slow)
	})
}
