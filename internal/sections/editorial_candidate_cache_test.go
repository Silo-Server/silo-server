package sections

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/catalog"
)

func TestCachedEditorialCandidatesSeparatesAccessScopeAndExpires(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 5, 2, 12, 0, 0, 0, time.UTC)
	f := &Fetcher{
		Clock: fixedClock(now),
	}
	calls := 0
	loader := func(context.Context, string, *int, []int, catalog.AccessFilter) ([]string, error) {
		calls++
		return []string{time.Unix(int64(calls), 0).UTC().Format(time.RFC3339)}, nil
	}

	filter := catalog.AccessFilter{MaturityLimits: access.MaturityLimits{MaxContentRating: "PG-13"}}
	if _, err := f.cachedEditorialCandidates(context.Background(), "actor", nil, nil, filter, time.Hour, loader); err != nil {
		t.Fatalf("first cachedEditorialCandidates: %v", err)
	}
	if _, err := f.cachedEditorialCandidates(context.Background(), "actor", nil, nil, catalog.AccessFilter{
		MaturityLimits: access.MaturityLimits{MaxContentRating: "R"},
	}, time.Hour, loader); err != nil {
		t.Fatalf("different filter cachedEditorialCandidates: %v", err)
	}

	f.Clock = fixedClock(now.Add(2 * time.Hour))
	if _, err := f.cachedEditorialCandidates(context.Background(), "actor", nil, nil, filter, time.Hour, loader); err != nil {
		t.Fatalf("expired cachedEditorialCandidates: %v", err)
	}

	if calls != 3 {
		t.Fatalf("loader calls = %d, want 3", calls)
	}
}

func TestCachedEditorialCandidatesSeparatesNilAndEmptyLibraryScope(t *testing.T) {
	t.Parallel()

	f := &Fetcher{
		Clock: fixedClock(time.Date(2026, 5, 2, 12, 0, 0, 0, time.UTC)),
	}
	calls := 0
	loader := func(context.Context, string, *int, []int, catalog.AccessFilter) ([]string, error) {
		calls++
		return []string{"ok"}, nil
	}

	if _, err := f.cachedEditorialCandidates(context.Background(), "actor", nil, nil, catalog.AccessFilter{}, time.Hour, loader); err != nil {
		t.Fatalf("nil scope cachedEditorialCandidates: %v", err)
	}
	if _, err := f.cachedEditorialCandidates(context.Background(), "actor", nil, []int{}, catalog.AccessFilter{}, time.Hour, loader); err != nil {
		t.Fatalf("empty scope cachedEditorialCandidates: %v", err)
	}

	if calls != 2 {
		t.Fatalf("loader calls = %d, want 2", calls)
	}
}

func TestEditorialCandidateCacheBoundsAndTTLExpiry(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		c := newEditorialCandidateCacheWithMaxEntries(3)
		now := time.Now()
		c.set("k1", []string{"1"}, now, 25*time.Millisecond)
		time.Sleep(2 * time.Millisecond) //nolint:forbidigo // synctest fake clock.
		c.set("k2", []string{"2"}, now, 25*time.Millisecond)
		time.Sleep(2 * time.Millisecond) //nolint:forbidigo // synctest fake clock.
		c.set("k3", []string{"3"}, now, 25*time.Millisecond)
		// Touch k1 so k2 becomes the least recently used entry.
		time.Sleep(2 * time.Millisecond) //nolint:forbidigo // synctest fake clock.
		if _, ok := c.get("k1", now); !ok {
			t.Fatal("expected k1 hit")
		}
		c.set("k4", []string{"4"}, now, 25*time.Millisecond)

		c.mu.Lock()
		count := len(c.entries)
		_, hasK2 := c.entries["k2"]
		c.mu.Unlock()
		if count != 3 || hasK2 {
			t.Fatalf("after bounded insert: len=%d hasK2=%v, want len=3 and k2 evicted", count, hasK2)
		}

		// TTL expiry timer releases expired entries and stops itself once empty.
		time.Sleep(35 * time.Millisecond) //nolint:forbidigo // synctest fake clock.
		synctest.Wait()
		c.mu.Lock()
		empty := len(c.entries) == 0 && c.expiry == nil
		c.mu.Unlock()
		if !empty {
			t.Fatal("editorialCandidateCache did not expire entries after TTL")
		}
	})
}
