package cache

import (
	"fmt"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

func TestTTLCacheLazySweeperStartsOnSetAndStopsWhenEmpty(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newTTLCacheWithSweepInterval[string](15 * time.Millisecond)
		defer c.Close()

		// Empty cache has no active timer.
		c.mu.RLock()
		hasTimer := c.sweepTimer != nil
		c.mu.RUnlock()
		if hasTimer {
			t.Fatal("empty TTLCache armed a sweep timer before any Set")
		}

		c.Set("k1", "v1", 20*time.Millisecond)
		if got, ok := c.Get("k1"); !ok || got != "v1" {
			t.Fatalf("Get(k1) = %q, %v; want v1, true", got, ok)
		}

		c.mu.RLock()
		hasTimer = c.sweepTimer != nil
		c.mu.RUnlock()
		if !hasTimer {
			t.Fatal("Set did not arm the sweep timer")
		}

		// Once entries expire, sweep removes them and disarms the timer.
		time.Sleep(45 * time.Millisecond) //nolint:forbidigo // synctest fake clock.
		synctest.Wait()
		c.mu.RLock()
		idle := len(c.entries) == 0 && c.sweepTimer == nil
		c.mu.RUnlock()
		if !idle {
			t.Fatal("TTLCache did not sweep expired entries and disarm timer")
		}

		// Setting again after going empty re-arms the timer cleanly.
		c.Set("k2", "v2", 10*time.Millisecond)
		c.mu.RLock()
		rearmed := c.sweepTimer != nil
		c.mu.RUnlock()
		if !rearmed {
			t.Fatal("Set after empty did not re-arm sweep timer")
		}

		// Invalidate emptying the map stops the timer immediately.
		c.Invalidate("k2")
		c.mu.RLock()
		stopped := len(c.entries) == 0 && c.sweepTimer == nil
		c.mu.RUnlock()
		if !stopped {
			t.Fatal("Invalidate emptying the cache did not disarm sweep timer")
		}
	})
}

func TestTTLCacheInvalidatePrefixBoundedAndClose(t *testing.T) {
	c := NewBoundedTTLCache[int](3)
	for i := range 5 {
		c.Set(fmt.Sprintf("p:%d", i), i, time.Minute)
	}
	c.mu.RLock()
	n := len(c.entries)
	c.mu.RUnlock()
	if n > 3 {
		t.Fatalf("bounded cache holds %d entries, want <= 3", n)
	}

	c.InvalidatePrefix("p:")
	c.mu.RLock()
	empty := len(c.entries) == 0 && c.sweepTimer == nil
	c.mu.RUnlock()
	if !empty {
		t.Fatal("InvalidatePrefix did not clear entries and stop sweep timer")
	}

	// Close is idempotent and prevents future sweep timers.
	c.Close()
	c.Close()
	c.Set("after-close", 1, time.Minute)
	c.mu.RLock()
	timerAfterClose := c.sweepTimer != nil
	c.mu.RUnlock()
	if timerAfterClose {
		t.Fatal("Set after Close armed a sweep timer")
	}
}

func TestTTLCacheConcurrentSetInvalidateClose(t *testing.T) {
	c := newTTLCacheWithSweepInterval[int](5 * time.Millisecond)
	started := make(chan struct{}, 4)
	release := make(chan struct{})
	var wg sync.WaitGroup
	for g := range 4 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			c.Set(fmt.Sprintf("k-%d-init", id), id, 5*time.Millisecond)
			started <- struct{}{}
			<-release
			for i := range 50 {
				key := fmt.Sprintf("k-%d-%d", id, i%5)
				c.Set(key, i, 5*time.Millisecond)
				_, _ = c.Get(key)
				if i%7 == 0 {
					c.Invalidate(key)
				}
			}
		}(g)
	}
	for range 4 {
		<-started
	}
	close(release)
	c.Close()
	wg.Wait()

	c.mu.RLock()
	timerAfterClose := c.sweepTimer != nil
	c.mu.RUnlock()
	if timerAfterClose {
		t.Fatal("concurrent Set resurrected sweep timer after Close")
	}
}
