package catalog

import (
	"context"
	"testing"
	"testing/synctest"
	"time"
)

func TestQueryCacheIdleExpiryClearsAndShrinks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newQueryCache[[]string](25*time.Millisecond, 100, 2, time.Second, func(v []string) int { return len(v) })

		if _, err := c.get(t.Context(), "k1", func(context.Context) ([]string, error) {
			return []string{"a", "b"}, nil
		}); err != nil {
			t.Fatalf("get k1: %v", err)
		}

		c.mu.Lock()
		armed := c.expiry != nil && len(c.entries) == 1 && c.used == 2
		c.mu.Unlock()
		if !armed {
			t.Fatal("expected cache to arm idle expiry timer on store")
		}

		// Store a second entry shortly before k1 expires to verify multi-entry
		// rescheduling preserves fresh entries until their own expiry.
		time.Sleep(15 * time.Millisecond) //nolint:forbidigo // synctest fake clock.
		if _, err := c.get(t.Context(), "k2", func(context.Context) ([]string, error) {
			return []string{"c"}, nil
		}); err != nil {
			t.Fatalf("get k2: %v", err)
		}

		// At 32ms (after k1's 25ms TTL, before k2's 40ms TTL), only k1 should
		// have been swept and the timer must stay armed for k2.
		time.Sleep(17 * time.Millisecond) //nolint:forbidigo // synctest fake clock.
		synctest.Wait()
		c.mu.Lock()
		_, hasK1 := c.entries["k1"]
		_, hasK2 := c.entries["k2"]
		partialOK := !hasK1 && hasK2 && c.used == 1 && c.expiry != nil
		c.mu.Unlock()
		if !partialOK {
			t.Fatalf("first sweep did not preserve k2 only (hasK1=%v hasK2=%v)", hasK1, hasK2)
		}

		time.Sleep(20 * time.Millisecond) //nolint:forbidigo // synctest fake clock.
		synctest.Wait()
		c.mu.Lock()
		cleared := len(c.entries) == 0 && c.used == 0 && c.expiry == nil
		c.mu.Unlock()
		if !cleared {
			t.Fatal("queryCache did not expire and disarm its idle timer")
		}

		// Storing again after going empty re-arms the expiry timer cleanly.
		if _, err := c.get(t.Context(), "k3", func(context.Context) ([]string, error) {
			return []string{"d"}, nil
		}); err != nil {
			t.Fatalf("get k3: %v", err)
		}
		c.mu.Lock()
		rearmed := c.expiry != nil && len(c.entries) == 1
		c.mu.Unlock()
		if !rearmed {
			t.Fatal("expected queryCache to re-arm expiry timer on new store after idle")
		}
		c.mu.Lock()
		c.resetEmptyLocked()
		c.mu.Unlock()
	})
}
