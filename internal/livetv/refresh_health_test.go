package livetv

import (
	"testing"
	"time"
)

func TestNextRefresh(t *testing.T) {
	last := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		name     string
		status   SourceStatus
		failures int
		interval time.Duration
		want     time.Duration
	}{
		{"a source that works", SourceOK, 0, 6 * time.Hour, 6 * time.Hour},
		{"held is no failure", SourceHeld, 0, 6 * time.Hour, 6 * time.Hour},
		{"one failure", SourceFailed, 1, 6 * time.Hour, 5 * time.Minute},
		{"three", SourceFailed, 3, 6 * time.Hour, 30 * time.Minute},
		{"many", SourceFailed, 40, 6 * time.Hour, time.Hour},
		{"never later than the interval", SourceFailed, 4, 15 * time.Minute, 15 * time.Minute},
	} {
		if at, ok := NextRefresh(c.status, &last, c.failures, c.interval); !ok || !at.Equal(last.Add(c.want)) {
			t.Errorf("%s: %v, %v; want %v after", c.name, at.Sub(last), ok, c.want)
		}
	}
	if _, ok := NextRefresh(SourceFailed, &last, 1, 0); ok {
		t.Error("a source refreshed by hand alone is retried")
	}
	if at, ok := NextRefresh(SourceNeverRefreshed, nil, 0, time.Hour); !ok || !at.IsZero() {
		t.Errorf("a source never read is due at %v, %v; want at once", at, ok)
	}
}

// TestAGuideIsReadEarlyOnce pins when a guide whose listings run short is
// read between two planned refreshes: once, no sooner than halfway, and not
// again for a week when it brought nothing later.
func TestAGuideIsReadEarlyOnce(t *testing.T) {
	start := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	ends := func(now time.Time, short int, after time.Duration) []time.Time {
		out := make([]time.Time, 100)
		for i := range out {
			out[i] = now.Add(72 * time.Hour)
			if i < short {
				out[i] = now.Add(after)
			}
		}
		return out
	}
	source := GuideSource{RefreshInterval: 12 * time.Hour, Status: SourceOK}
	for _, c := range []struct {
		name string
		ends []time.Time
		want time.Duration // 0 for no early refresh
	}{
		{"a tenth runs out in ten hours", ends(start, 10, 10*time.Hour), 9*time.Hour + 30*time.Minute},
		{"fewer than a tenth", ends(start, 9, 10*time.Hour), 0},
		{"after the next refresh anyway", ends(start, 50, 13*time.Hour), 0},
		{"within the hour: halfway, not at once", ends(start, 17, 35*time.Minute), 6 * time.Hour},
		{"no listings", nil, 0},
	} {
		at := source.NextEarly(c.ends, start).EarlyRefreshAt
		if (at == nil) != (c.want == 0) || at != nil && at.Sub(start) != c.want {
			t.Errorf("%s: %v; want %v from now", c.name, at, c.want)
		}
	}

	// read is the source after a refresh at now.
	read := func(source GuideSource, now time.Time, ends []time.Time) GuideSource {
		source.GuideEarly, source.LastRefreshAt = source.NextEarly(ends, now), &now
		return source
	}
	planned := read(source, start, ends(start, 17, 35*time.Minute))
	at := start.Add(6 * time.Hour)
	helped := read(planned, at, ends(at, 17, 8*time.Hour))
	if helped.EarlyRefreshAt != nil || helped.EarlyIdleAt != nil {
		t.Errorf("after an early refresh that helped: %+v; want the planned one next", helped.GuideEarly)
	}
	next := at.Add(12 * time.Hour)
	if again := read(helped, next, ends(next, 17, 35*time.Minute)); again.EarlyRefreshAt == nil {
		t.Error("no early refresh in the next interval, though the last one helped")
	}
	same := read(planned, at, ends(start, 17, 35*time.Minute))
	if same.EarlyRefreshAt != nil || same.EarlyIdleAt == nil {
		t.Fatalf("after an early refresh that brought nothing later: %+v", same.GuideEarly)
	}
	if again := read(same, next, ends(next, 17, 35*time.Minute)); again.EarlyRefreshAt != nil {
		t.Error("read early again though the last one brought nothing later")
	}
	later := at.Add(GuideEarlyRest)
	if again := read(same, later, ends(later, 17, 35*time.Minute)); again.EarlyRefreshAt == nil {
		t.Error("never read early again")
	}
}
