package recommendations

import (
	"maps"
	"math"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/userstore"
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

// A player saves its position every few seconds, and each reported change
// rebuilds the profile's recommendations. A save that changes nothing they are
// built from must not count, and one that does must.
func TestProgressChangesSignals(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	const day = 24 * time.Hour
	at := func(percent float64, ago time.Duration) userstore.WatchProgress {
		return userstore.WatchProgress{
			PositionSeconds: percent, DurationSeconds: 100, UpdatedAt: now.Add(-ago).Format(time.RFC3339Nano),
		}
	}
	finished := func(ago time.Duration) userstore.WatchProgress {
		wp := at(0, ago)
		wp.Completed = true
		return wp
	}
	var none userstore.WatchProgress // no progress yet
	rewatched := at(5, 0)
	rewatched.Completed = true

	for _, tc := range []struct {
		name   string
		before userstore.WatchProgress
		after  userstore.WatchProgress
		want   bool
	}{
		{"a new title's first seconds", none, at(5, 0), false},
		{"a position below half", at(20, 10*time.Second), at(45, 0), false},
		{"reaching half", at(49, 10*time.Second), at(50, 0), true},
		{"a position past half", at(60, 10*time.Second), at(61, 0), false},
		{"seeking back below half", at(60, 10*time.Second), at(20, 0), true},
		{"resuming past half days later", at(60, 2*day), at(61, 0), true},
		{"finishing", at(89, 10*time.Second), finished(0), true},
		{"finishing at the weight the credits already had", at(92, 10*time.Second), finished(0), true},
		{"a repeated finish", finished(10 * time.Second), finished(0), false},
		{"starting a title finished last year again", finished(365 * day), rewatched, true},
		{"resuming an abandoned title", at(5, 20*day), at(6, 0), true},
		{"syncing a title abandoned offline", none, at(5, 20*day), true},
	} {
		if got := ProgressChangesSignals(tc.before, tc.after, now); got != tc.want {
			t.Errorf("%s: changes signals = %v, want %v", tc.name, got, tc.want)
		}
	}
}
