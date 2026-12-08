package catalog

import (
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/models"
)

const (
	testSeries   = "series-tvdb-100"
	testEpisode1 = "episode-tvdb-100-1-1"
	testEpisode2 = "episode-tvdb-100-1-2"
	testOther    = "series-tvdb-200"
	testOtherEp  = "episode-tvdb-200-1-1"
	testMovie    = "movie-tmdb-300"
)

func newTestOverlayCache(now *time.Time) *overlaySummaryCache {
	c := newOverlaySummaryCache()
	c.now = func() time.Time { return *now }
	return c
}

// fill looks ids up and stores a 1080p summary for each miss, as a load does.
func fill(t *testing.T, c *overlaySummaryCache, scope string, ids ...string) {
	t.Helper()
	_, misses, epoch := c.lookup(scope, ids)
	loaded := make(map[string]*models.OverlaySummary, len(misses))
	for _, id := range misses {
		loaded[id] = &models.OverlaySummary{Resolution: "1080p"}
	}
	c.store(scope, misses, loaded, epoch)
}

func cachedMisses(c *overlaySummaryCache, scope string, ids ...string) []string {
	_, misses, _ := c.lookup(scope, ids)
	slices.Sort(misses)
	return misses
}

func TestOverlaySummaryCacheHitsAndMisses(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	c := newTestOverlayCache(&now)
	scope := overlaySummaryScopeKey(AccessFilter{}, overlaySectionTies)

	_, misses, epoch := c.lookup(scope, []string{testMovie, testSeries, testMovie})
	if !slices.Equal(misses, []string{testMovie, testSeries}) {
		t.Fatalf("cold misses = %v, want each card once", misses)
	}
	// The series has no badge winner: its absence is cached too.
	c.store(scope, misses, map[string]*models.OverlaySummary{testMovie: {Resolution: "2160p"}}, epoch)

	got, misses, _ := c.lookup(scope, []string{testMovie, testSeries, testEpisode1})
	if !slices.Equal(misses, []string{testEpisode1}) {
		t.Fatalf("warm misses = %v, want only the new card", misses)
	}
	if got[testMovie] == nil || got[testMovie].Resolution != "2160p" || got[testSeries] != nil {
		t.Fatalf("hits = %#v", got)
	}
	// A caller mutating its result cannot change the cached badge.
	got[testMovie].Resolution = "480p"
	if again, _, _ := c.lookup(scope, []string{testMovie}); again[testMovie].Resolution != "2160p" {
		t.Fatalf("cached badge changed to %q", again[testMovie].Resolution)
	}
}

func TestOverlaySummaryCacheSeparatesBadgeScopes(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	c := newTestOverlayCache(&now)
	base := AccessFilter{AllowedLibraryIDs: []int{1, 2}}
	fill(t, c, overlaySummaryScopeKey(base, overlaySectionTies), testMovie)

	for name, scope := range map[string]string{
		"unrestricted libraries": overlaySummaryScopeKey(AccessFilter{}, overlaySectionTies),
		"no libraries":           overlaySummaryScopeKey(AccessFilter{AllowedLibraryIDs: []int{}}, overlaySectionTies),
		"other libraries":        overlaySummaryScopeKey(AccessFilter{AllowedLibraryIDs: []int{1}}, overlaySectionTies),
		"disabled library":       overlaySummaryScopeKey(AccessFilter{AllowedLibraryIDs: []int{1, 2}, DisabledLibraryIDs: []int{2}}, overlaySectionTies),
		"quality ceiling":        overlaySummaryScopeKey(AccessFilter{AllowedLibraryIDs: []int{1, 2}, MaxPlaybackQuality: "1080p"}, overlaySectionTies),
		"catalog ties":           overlaySummaryScopeKey(base, overlayCatalogTies),
	} {
		if misses := cachedMisses(c, scope, testMovie); len(misses) != 1 {
			t.Errorf("%s: served the other scope's badge", name)
		}
	}
	// Row-level boundaries and identity do not change which file wins.
	same := AccessFilter{AllowedLibraryIDs: []int{2, 1}, MaxContentRating: "PG", UserID: 7}
	if misses := cachedMisses(c, overlaySummaryScopeKey(same, overlaySectionTies), testMovie); len(misses) != 0 {
		t.Fatal("equivalent badge scope missed")
	}
}

func TestOverlaySummaryCacheEvictsItemSeriesAndEpisodes(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	scopes := []string{
		overlaySummaryScopeKey(AccessFilter{}, overlaySectionTies),
		overlaySummaryScopeKey(AccessFilter{}, overlayCatalogTies),
	}
	all := []string{testSeries, testEpisode1, testEpisode2, testOther, testOtherEp, testMovie}

	for _, tc := range []struct {
		name    string
		evict   string
		evicted []string
	}{
		// A file change names its episode; a multi-episode file also badges
		// the series' later episodes.
		{"episode", testEpisode2, []string{testEpisode1, testEpisode2, testSeries}},
		{"series", testSeries, []string{testEpisode1, testEpisode2, testSeries}},
		{"movie", testMovie, []string{testMovie}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newTestOverlayCache(&now)
			for _, scope := range scopes {
				fill(t, c, scope, all...)
			}
			c.evict(tc.evict)
			for _, scope := range scopes {
				if misses := cachedMisses(c, scope, all...); !slices.Equal(misses, tc.evicted) {
					t.Fatalf("misses after evicting %s = %v, want %v", tc.evict, misses, tc.evicted)
				}
			}
		})
	}
}

func TestOverlaySummaryCacheSkipsLoadsThatRacedAnEviction(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	c := newTestOverlayCache(&now)
	scope := overlaySummaryScopeKey(AccessFilter{}, overlaySectionTies)

	_, misses, epoch := c.lookup(scope, []string{testMovie})
	// The file changes while the query that read its old values runs.
	c.evict(testMovie)
	c.store(scope, misses, map[string]*models.OverlaySummary{testMovie: {Resolution: "720p"}}, epoch)
	if misses := cachedMisses(c, scope, testMovie); len(misses) != 1 {
		t.Fatal("a load that started before the eviction cached its result")
	}
	fill(t, c, scope, testMovie)
	if misses := cachedMisses(c, scope, testMovie); len(misses) != 0 {
		t.Fatal("a load after the eviction was not cached")
	}

	// An episode's change reaches its series and every sibling, cached or
	// not; cards it does not reach are still stored.
	all := []string{testSeries, testEpisode1, testOther, testOtherEp}
	_, misses, epoch = c.lookup(scope, all)
	c.evict(testEpisode2)
	c.store(scope, misses, map[string]*models.OverlaySummary{}, epoch)
	if misses := cachedMisses(c, scope, all...); !slices.Equal(misses, []string{testEpisode1, testSeries}) {
		t.Fatalf("misses after a racing sibling eviction = %v", misses)
	}

	// Once the guard forgets evicted IDs, loads that started earlier store nothing.
	_, misses, epoch = c.lookup(scope, []string{testEpisode1})
	for i := range overlaySummaryEvictionMemory + 1 {
		c.evict("movie-tmdb-" + strconv.Itoa(i))
	}
	c.store(scope, misses, map[string]*models.OverlaySummary{}, epoch)
	if misses := cachedMisses(c, scope, testEpisode1); len(misses) != 1 {
		t.Fatal("a load older than the guard's memory was stored")
	}
}

func TestOverlaySummaryCacheExpiresAfterTTL(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	c := newTestOverlayCache(&now)
	scope := overlaySummaryScopeKey(AccessFilter{}, overlaySectionTies)
	fill(t, c, scope, testEpisode1)

	now = now.Add(overlaySummaryCacheTTL - time.Second)
	if misses := cachedMisses(c, scope, testEpisode1); len(misses) != 0 {
		t.Fatal("entry expired early")
	}
	now = now.Add(time.Second)
	if misses := cachedMisses(c, scope, testEpisode1); len(misses) != 1 {
		t.Fatal("entry served past its TTL")
	}
	// The next store sweeps the expired entry and its series index.
	fill(t, c, scope, testMovie)
	if c.entries != 1 || len(c.seriesCards) != 0 {
		t.Fatalf("after sweep: %d entries, series index %v", c.entries, c.seriesCards)
	}
}
