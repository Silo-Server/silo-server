package tv

import (
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"
)

var scheduleNow = time.Date(2026, 12, 2, 20, 30, 0, 0, time.UTC)

// scheduleCandidates is a small library: files 1 to 7 of unequal lengths,
// aired and added in file order.
func scheduleCandidates() []Candidate {
	minutes := []int{22, 95, 41, 118, 30, 63, 12}
	out := make([]Candidate, len(minutes))
	for i, m := range minutes {
		day := time.Date(2020, 1, 1+i, 0, 0, 0, 0, time.UTC)
		out[i] = Candidate{FileID: i + 1, Duration: time.Duration(m) * time.Minute, ItemID: "series", AiredAt: day, AddedAt: day}
	}
	return out
}

func scheduleRule(ordering RuleOrdering, seed int64) Rule {
	// Anchored a month back, so the window starts many passes into the order.
	return Rule{ChannelID: "channel", Ordering: ordering, Seed: seed, AnchorAt: scheduleNow.Add(-30 * 24 * time.Hour)}
}

func onAir(t *testing.T, timeline []Slot, at time.Time) (int, Slot) {
	t.Helper()
	for i, slot := range timeline {
		if slot.OnAir(at) {
			return i, slot
		}
	}
	t.Fatalf("no slot on air at %s", at)
	return 0, Slot{}
}

// requireUnbroken fails unless each slot starts when the one before it ends.
func requireUnbroken(t *testing.T, timeline []Slot) {
	t.Helper()
	for i := 1; i < len(timeline); i++ {
		if !timeline[i].StartAt.Equal(timeline[i-1].EndAt) {
			t.Fatalf("slot %d starts at %s, but slot %d ends at %s", i, timeline[i].StartAt, i-1, timeline[i-1].EndAt)
		}
	}
}

func equalTimelines(a, b []Slot) bool {
	return slices.EqualFunc(a, b, func(x, y Slot) bool {
		return x.StartAt.Equal(y.StartAt) && x.EndAt.Equal(y.EndAt) && x.FileID == y.FileID
	})
}

func TestRebuildGivesTheSameTimelineForTheSameRule(t *testing.T) {
	window := WindowAt(scheduleNow)
	rule := scheduleRule(RuleOrderingShuffle, 7)
	first, capped := Rebuild(rule, scheduleCandidates(), nil, scheduleNow, window)

	if capped || len(first) == 0 || first[0].StartAt.After(window.Start) || first[len(first)-1].EndAt.Before(window.End) {
		t.Fatalf("timeline covers %d slots and not the whole window (stopped at the slot limit: %t)", len(first), capped)
	}
	requireUnbroken(t, first)

	// Another server reads the same candidates in another order.
	reversed := scheduleCandidates()
	slices.Reverse(reversed)
	if again, _ := Rebuild(rule, reversed, nil, scheduleNow, window); !equalTimelines(first, again) {
		t.Fatal("the same rule and candidates gave a different timeline")
	}
	if other, _ := Rebuild(scheduleRule(RuleOrderingShuffle, 8), scheduleCandidates(), nil, scheduleNow, window); equalTimelines(first, other) {
		t.Fatal("another seed gave the same timeline")
	}

	// An hour later nothing changed: the run that continues from the stored
	// slots and a run from the anchor alone agree, and every slot still in
	// the window is where it was.
	later := scheduleNow.Add(time.Hour)
	continued, _ := Rebuild(rule, scheduleCandidates(), first, later, WindowAt(later))
	if fromAnchor, _ := Rebuild(rule, scheduleCandidates(), nil, later, WindowAt(later)); !equalTimelines(continued, fromAnchor) {
		t.Fatal("continuing from stored slots and starting from the anchor disagree")
	}
	_, firstOnAir := onAir(t, first, scheduleNow)
	if at := slices.IndexFunc(continued, func(s Slot) bool { return s.StartAt.Equal(firstOnAir.StartAt) }); at < 0 ||
		!equalTimelines(continued[at:at+50], first[slices.Index(first, firstOnAir):][:50]) {
		t.Fatal("an unchanged rule moved slots on the next run")
	}
}

func TestRuleEditKeepsTheSlotOnAir(t *testing.T) {
	window := WindowAt(scheduleNow)
	before, _ := Rebuild(scheduleRule(RuleOrderingShuffle, 7), scheduleCandidates(), nil, scheduleNow, window)
	at, playing := onAir(t, before, scheduleNow)

	edited := scheduleRule(RuleOrderingOldest, 7)
	after, _ := Rebuild(edited, scheduleCandidates(), before, scheduleNow, window)

	if !equalTimelines(after[:at+1], before[:at+1]) {
		t.Fatalf("slots up to the one on air changed: got %+v, want %+v", after[:at+1], before[:at+1])
	}
	requireUnbroken(t, after)
	// The new order takes over after it: in aired order file n+1 follows n.
	next := playing.FileID%len(scheduleCandidates()) + 1
	if after[at+1].FileID != next || after[at+2].FileID != next%len(scheduleCandidates())+1 {
		t.Fatalf("after file %d the edited rule plays %d then %d, want aired order", playing.FileID, after[at+1].FileID, after[at+2].FileID)
	}
}

func TestRemovedFileClosesTheGap(t *testing.T) {
	window := WindowAt(scheduleNow)
	rule := scheduleRule(RuleOrderingShuffle, 7)
	before, _ := Rebuild(rule, scheduleCandidates(), nil, scheduleNow, window)
	at, playing := onAir(t, before, scheduleNow)

	// The file on air leaves the library: its slots are gone from the stored
	// timeline and it is no longer a candidate.
	stored := slices.DeleteFunc(slices.Clone(before), func(s Slot) bool { return s.FileID == playing.FileID })
	candidates := slices.DeleteFunc(scheduleCandidates(), func(c Candidate) bool { return c.FileID == playing.FileID })
	after, _ := Rebuild(rule, candidates, stored, scheduleNow, window)

	if slices.ContainsFunc(after, func(s Slot) bool { return s.FileID == playing.FileID }) {
		t.Fatal("the removed file is still scheduled")
	}
	// The file that followed it moves up to where the hole began, and from
	// the slot before the hole the timeline is whole again.
	filled := slices.IndexFunc(after, func(s Slot) bool { return s.StartAt.Equal(playing.StartAt) })
	if filled < 1 || after[filled].FileID != before[at+1].FileID {
		t.Fatalf("the hole at %s was not filled with file %d from its start: %+v", playing.StartAt, before[at+1].FileID, after)
	}
	requireUnbroken(t, after[filled-1:])
	onAir(t, after, scheduleNow)
}

func TestSlotChangesExactlyAtItsEnd(t *testing.T) {
	timeline, _ := Rebuild(scheduleRule(RuleOrderingOldest, 0), scheduleCandidates(), nil, scheduleNow, WindowAt(scheduleNow))
	at, playing := onAir(t, timeline, scheduleNow)
	next := timeline[at+1]

	lastInstant := playing.EndAt.Add(-time.Nanosecond)
	if !playing.OnAir(lastInstant) || next.OnAir(lastInstant) || playing.PositionAt(lastInstant) != playing.EndAt.Sub(playing.StartAt)-time.Nanosecond {
		t.Fatalf("an instant before %s: slot on air %t, next on air %t, position %s",
			playing.EndAt, playing.OnAir(lastInstant), next.OnAir(lastInstant), playing.PositionAt(lastInstant))
	}
	if playing.OnAir(playing.EndAt) || !next.OnAir(playing.EndAt) || next.PositionAt(playing.EndAt) != 0 {
		t.Fatalf("at %s: ended slot on air %t, next on air %t at position %s",
			playing.EndAt, playing.OnAir(playing.EndAt), next.OnAir(playing.EndAt), next.PositionAt(playing.EndAt))
	}
}

func TestRebuildWithNothingToPlayAddsNoSlots(t *testing.T) {
	window := WindowAt(scheduleNow)
	rule := scheduleRule(RuleOrderingShuffle, 7)
	kept := Slot{StartAt: scheduleNow.Add(-time.Minute), EndAt: scheduleNow.Add(time.Minute), FileID: 1}
	for name, candidates := range map[string][]Candidate{
		"no candidates": nil,
		"no durations":  {{FileID: 1}, {FileID: 2, Duration: 900 * time.Millisecond}, {FileID: 3, Duration: -time.Hour}},
	} {
		if got, _ := Rebuild(rule, candidates, nil, scheduleNow, window); len(got) != 0 {
			t.Errorf("%s: got %d slots, want none", name, len(got))
		}
		if got, _ := Rebuild(rule, candidates, []Slot{kept}, scheduleNow, window); !equalTimelines(got, []Slot{kept}) {
			t.Errorf("%s: got %+v, want only the slot on air", name, got)
		}
	}
	// A file without a duration is skipped, not scheduled as an empty slot.
	mixed := append(scheduleCandidates(), Candidate{FileID: 99})
	if got, _ := Rebuild(rule, mixed, nil, scheduleNow, window); slices.ContainsFunc(got, func(s Slot) bool { return s.FileID == 99 }) {
		t.Error("a file without a duration was scheduled")
	}
}

// TestSlotLimitCountsSlotsStillToEnd pins the limit against files so short
// that the two days behind now alone hold more slots than it allows: the
// first run must still reach now and carry the full allowance past it.
func TestSlotLimitCountsSlotsStillToEnd(t *testing.T) {
	candidates := []Candidate{{FileID: 1, Duration: time.Second}, {FileID: 2, Duration: 2 * time.Second}}
	timeline, capped := Rebuild(scheduleRule(RuleOrderingOldest, 0), candidates, nil, scheduleNow, WindowAt(scheduleNow))

	onAir(t, timeline, scheduleNow)
	requireUnbroken(t, timeline)
	upcoming := 0
	for _, slot := range timeline {
		if slot.EndAt.After(scheduleNow) {
			upcoming++
		}
	}
	if !capped || upcoming != maxWindowSlots {
		t.Fatalf("stopped at the limit: %t, with %d slots still to end, want %d", capped, upcoming, maxWindowSlots)
	}
}

// TestAnchorBeforeTheEpochCountsAsTheEpoch covers the anchor a caller that
// leaves it out passes, Go's year 1, and one more than a Duration back.
func TestAnchorBeforeTheEpochCountsAsTheEpoch(t *testing.T) {
	window := WindowAt(scheduleNow)
	rule := scheduleRule(RuleOrderingShuffle, 7)
	rule.AnchorAt = time.Unix(0, 0)
	want, _ := Rebuild(rule, scheduleCandidates(), nil, scheduleNow, window)
	if len(want) == 0 || want[0].StartAt.After(window.Start) || want[len(want)-1].EndAt.Before(window.End) {
		t.Fatalf("anchored at the epoch the timeline has %d slots and does not cover the window", len(want))
	}
	requireUnbroken(t, want)
	for _, anchor := range []time.Time{{}, time.Date(1650, 1, 1, 0, 0, 0, 0, time.UTC)} {
		rule.AnchorAt = anchor
		if got, _ := Rebuild(rule, scheduleCandidates(), nil, scheduleNow, window); !equalTimelines(got, want) {
			t.Errorf("anchored at %s the timeline differs from the one anchored at the epoch", anchor)
		}
	}
}

// TestAiredAndAddedOrders pins the two orders that read the catalog's dates.
func TestAiredAndAddedOrders(t *testing.T) {
	day := func(d int) time.Time { return time.Date(2020, 1, d, 0, 0, 0, 0, time.UTC) }
	var undated time.Time
	episode := func(fileID int, series string, season, number int, aired time.Time) Candidate {
		return Candidate{FileID: fileID, Duration: time.Hour, ItemID: series, SeasonNumber: &season, EpisodeNumber: &number,
			AiredAt: aired, AddedAt: day(fileID)}
	}
	candidates := []Candidate{
		episode(1, "show", 1, 1, day(1)),
		episode(2, "show", 1, 2, undated), // follows the dated episode before it
		episode(3, "show", 1, 3, day(15)),
		episode(4, "show", 2, 1, undated), // opens its season: goes before the season's first dated episode
		episode(5, "show", 2, 2, day(20)),
		episode(6, "show", 3, 1, undated), // a season without dates follows the series' last dated episode
		{FileID: 7, Duration: time.Hour, ItemID: "movie-a", AiredAt: day(10), AddedAt: day(7)},
		{FileID: 8, Duration: time.Hour, ItemID: "movie-b", AddedAt: day(8)}, // nothing to date it by: last
		episode(9, "unaired", 1, 1, undated),                                 // nor this
		// Only a year is known: placed at 1 January of it, so before every 2020 date.
		{FileID: 10, Duration: time.Hour, ItemID: "movie-1999", TitleDate: time.Date(1999, 1, 1, 0, 0, 0, 0, time.UTC), AddedAt: day(10)},
		{FileID: 11, Duration: time.Hour, ItemID: "movie-1985", TitleDate: time.Date(1985, 1, 1, 0, 0, 0, 0, time.UTC), AddedAt: day(11)},
		// A dated file keeps its own date whatever its title's.
		{FileID: 12, Duration: time.Hour, ItemID: "movie-c", AiredAt: day(12), TitleDate: time.Date(1970, 1, 1, 0, 0, 0, 0, time.UTC), AddedAt: day(12)},
	}
	// A series without a dated episode is placed by the series' date, in season and episode order.
	for _, c := range []Candidate{episode(14, "old-show", 1, 2, undated), episode(13, "old-show", 1, 1, undated)} {
		c.TitleDate = time.Date(1990, 6, 1, 0, 0, 0, 0, time.UTC)
		candidates = append(candidates, c)
	}
	slices.Reverse(candidates)
	for ordering, want := range map[RuleOrdering][]int{
		RuleOrderingOldest: {11, 13, 14, 10, 1, 2, 7, 12, 3, 4, 5, 6, 8, 9},
		RuleOrderingAdded:  {14, 13, 12, 11, 10, 9, 8, 7, 6, 5, 4, 3, 2, 1}, // newest in the library first
	} {
		var got []int
		for _, c := range orderCandidates(Rule{Ordering: ordering}, slices.Clone(candidates)) {
			got = append(got, c.FileID)
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s order = %v, want %v", ordering, got, want)
		}
	}
}

func TestParseSelector(t *testing.T) {
	valid := `{"library_ids": [3, 4], "genres": ["Comedy"], "series_id": "123", "library_collection_id": "456"}`
	got, err := ParseSelector(json.RawMessage(valid))
	if err != nil || !slices.Equal(got.LibraryIDs, []int{3, 4}) || !slices.Equal(got.Genres, []string{"Comedy"}) ||
		got.SeriesID != "123" || got.LibraryCollectionID != "456" {
		t.Fatalf("ParseSelector(%s) = %+v, %v", valid, got, err)
	}
	if empty, err := ParseSelector(json.RawMessage(`{}`)); err != nil || !empty.IsEmpty() {
		t.Fatalf("ParseSelector({}) = %+v, %v, want the empty selector", empty, err)
	}
	for name, raw := range map[string]string{
		"not an object":        `[1]`,
		"null":                 `null`,
		"unknown field":        `{"profile_id": "p1"}`,
		"wrong type":           `{"library_ids": "3"}`,
		"library id below one": `{"library_ids": [0]}`,
		"repeated library":     `{"library_ids": [3, 3]}`,
		"blank genre":          `{"genres": [" "]}`,
		"two objects":          `{} {}`,
		"trailing bracket":     `{}]`,
		"trailing brace":       `{}}`,
		"library id past int4": `{"library_ids": [99999999999]}`,
		"NUL in a string":      `{"series_id": "a\u0000b"}`,
		"key in another case":  `{"Series_ID": "123"}`,
	} {
		if _, err := ParseSelector(json.RawMessage(raw)); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("%s: ParseSelector(%s) error = %v, want ErrInvalidInput", name, raw, err)
		}
	}
}
