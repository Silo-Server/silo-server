package recommendations

import (
	"maps"
	"math"
	"testing"
	"time"
)

// TestImplicitSignalsJoinAnItemsSources: an item's progress, reading and
// rewatches weigh once, together, at the newest of their dates, whichever of
// them the profile has, and a series counts as one title. So does a book, by the
// edition that says most in its favor.
func TestImplicitSignalsJoinAnItemsSources(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	long := now.Add(-2 * 365 * 24 * time.Hour)
	episode := canonicalContentRef{Kind: canonicalKindEpisode, CanonicalID: "series", SeriesID: "series", SeasonNumber: 1, HasSeason: true}
	refs := map[string]canonicalContentRef{
		"movie":      {Kind: canonicalKindMovie, CanonicalID: "movie"},
		"rewatched":  {Kind: canonicalKindMovie, CanonicalID: "rewatched"},
		"only-again": {Kind: canonicalKindMovie, CanonicalID: "only-again"},
		"book":       {Kind: canonicalKindBook, CanonicalID: "book"},
		"heard":      {Kind: canonicalKindBook, CanonicalID: "two-editions"},
		"read":       {Kind: canonicalKindBook, CanonicalID: "two-editions"},
		"e1":         episode,
		"e2":         episode,
	}
	b := newImplicitSignalBuilder(
		[]WatchProgressRow{{MediaItemID: "book", PositionSeconds: 1, DurationSeconds: 1, Completed: true, UpdatedAt: now}},
		[]RewatchCount{{MediaItemID: "rewatched", Count: 2, LastWatchedAt: now}, {MediaItemID: "only-again", Count: 3, LastWatchedAt: now}},
		refs, now, 180)
	for _, id := range []string{"movie", "book", "rewatched", "e1", "e2", "gone"} {
		at := now
		if id == "book" || id == "rewatched" {
			at = long // the newer reading or rewatch dates the item
		}
		b.addProgress(WatchProgressRow{MediaItemID: id, Completed: true, UpdatedAt: at}, refs[id])
	}
	b.addProgress(WatchProgressRow{MediaItemID: "heard", PositionSeconds: 1, DurationSeconds: 100, UpdatedAt: long}, refs["heard"])
	b.addProgress(WatchProgressRow{MediaItemID: "read", Completed: true, UpdatedAt: now}, refs["read"])
	counts := map[string]int{}
	signals, completed := b.finish(counts)

	for id, want := range map[string]float64{
		"movie":        WeightWatchHigh,
		"book":         2 * WeightWatchHigh,
		"two-editions": WeightWatchHigh,
		"rewatched":    WeightWatchHigh + WeightRewatch,
		"only-again":   WeightRewatch,
	} {
		if math.Abs(signals[id]-want) > 1e-9 {
			t.Errorf("%s weighs %v, want %v", id, signals[id], want)
		}
	}
	if signals["series"] <= 0 || len(signals) != 6 {
		t.Errorf("signals = %v, want the series and five titles", signals)
	}
	if want := map[string]int{"watch_high": 5, "rewatch": 2}; !maps.Equal(counts, want) {
		t.Errorf("signal counts = %v, want %v", counts, want)
	}
	if want := map[string]struct{}{"movie": {}, "book": {}, "two-editions": {}, "rewatched": {}, "series": {}}; !maps.Equal(completed, want) {
		t.Errorf("completed = %v, want %v", completed, want)
	}
}
