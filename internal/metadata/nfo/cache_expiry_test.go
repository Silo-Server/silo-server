package nfo

import (
	"testing"
	"testing/synctest"
	"time"
)

func TestBoundedCacheExpiresWhenIdle(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c := &boundedCache[string, int]{idleAfter: 25 * time.Millisecond}
		c.put("dir", 42)
		if got, ok := c.get("dir"); !ok || got != 42 {
			t.Fatalf("get(dir) = (%d, %v), want (42, true)", got, ok)
		}

		time.Sleep(30 * time.Millisecond) //nolint:forbidigo // synctest fake clock.
		synctest.Wait()
		c.mu.Lock()
		empty := c.entries == nil && c.timer == nil
		c.mu.Unlock()
		if !empty {
			t.Fatal("boundedCache did not expire entries when idle")
		}
	})
}

func TestSharedListingCacheExpiresWhenIdle(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c := &sharedListingCache{ttl: 25 * time.Millisecond}
		modTime := time.Unix(100, 0)
		now := time.Now()
		c.put("/media/movies", modTime, now, map[string][]string{"a": {"A"}})
		if got, ok := c.get("/media/movies", modTime, now); !ok || len(got) != 1 {
			t.Fatalf("get before expiry = (%v, %v), want hit", got, ok)
		}

		time.Sleep(30 * time.Millisecond) //nolint:forbidigo // synctest fake clock.
		synctest.Wait()
		c.mu.Lock()
		empty := c.dirs == nil && c.timer == nil
		c.mu.Unlock()
		if !empty {
			t.Fatal("sharedListingCache did not expire entries when idle")
		}
	})
}
