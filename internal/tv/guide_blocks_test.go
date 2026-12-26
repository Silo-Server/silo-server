package tv

import (
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"
	"time"
)

// blockTestStart is a UTC half-hour mark.
var blockTestStart = time.Date(2026, 1, 2, 18, 0, 0, 0, time.UTC)

// timelineOf lays programs end to end from blockTestStart plus offset, each
// as long as its minutes says; a negative length is a gap of that length.
func timelineOf(offset time.Duration, minutes ...float64) []*Program {
	var slots []*Program
	at := blockTestStart.Add(offset)
	for i, m := range minutes {
		length := time.Duration(m * float64(time.Minute))
		if length < 0 {
			at = at.Add(-length)
			continue
		}
		slots = append(slots, &Program{ID: fmt.Sprintf("p%d", i), StartAt: at, EndAt: at.Add(length)})
		at = at.Add(length)
	}
	return slots
}

// noListingAt makes one slot of a timeline time without a listing.
func noListingAt(slots []*Program, n int) []*Program {
	slots[n].Origin = ProgramOriginPlaceholder
	return slots
}

// entryLine writes entries as "p0 [2 18:05-18:09] p3": a program by its id,
// a block by its count and span.
func entryLine(entries []guideEntry) string {
	var parts []string
	for _, entry := range entries {
		if entry.program != nil {
			parts = append(parts, entry.program.ID)
		} else {
			parts = append(parts, fmt.Sprintf("[%d %s-%s]", entry.programs, entry.startAt.Format("15:04"), entry.endAt.Format("15:04")))
		}
		if entry.noListing != nil {
			parts = append(parts, entry.noListing.ID)
		}
	}
	return strings.Join(parts, " ")
}

// TestGuideEntriesMergeRunsOfShortPrograms pins the rule a guide row's
// blocks are made by, with a five-minute minimum: two or more consecutive
// programs each under the minimum are one block; a short program alone
// between two long ones stays a program; a program of exactly the minimum is
// not short; a gap parts a run; a run is cut where a program starts at or
// after a UTC half-hour mark, so a short program left alone by the cut is a
// program; a minimum of zero merges nothing; and short time without a
// listing is part of a block only between two programs, and never counted.
func TestGuideEntriesMergeRunsOfShortPrograms(t *testing.T) {
	const five = 5 * time.Minute
	for name, c := range map[string]struct {
		slots   []*Program
		minimum time.Duration
		want    string
	}{
		"a run between two long programs":  {timelineOf(0, 10, 2, 2, 2, 10), five, "p0 [3 18:10-18:16] p4"},
		"a lone short program":             {timelineOf(0, 10, 2, 10), five, "p0 p1 p2"},
		"exactly the minimum is not short": {timelineOf(0, 5, 5, 2, 4.99), five, "p0 p1 [2 18:10-18:16]"},
		"a gap parts a run":                {timelineOf(0, 2, 2, -1, 2, 2), five, "[2 18:00-18:04] [2 18:05-18:09]"},
		"a gap leaves a lone program":      {timelineOf(0, 2, 2, -1, 2, 10), five, "[2 18:00-18:04] p3 p4"},
		// Four-minute programs from 18:20: the one that starts at 18:32 is the
		// first at or after the 18:30 mark, and starts a new block.
		"a run is cut at the half hour":      {timelineOf(20*time.Minute, 4, 4, 4, 4, 4, 4), five, "[3 18:20-18:32] [3 18:32-18:44]"},
		"the cut leaves a lone program":      {timelineOf(20*time.Minute, 4, 4, 4, 4, 20), five, "[3 18:20-18:32] p3 p4"},
		"a program across the mark is whole": {timelineOf(27*time.Minute, 2, 4, 2), five, "[2 18:27-18:33] p2"},
		"a minimum of zero merges nothing":   {timelineOf(0, 1, 1, 1), 0, "p0 p1 p2"},
		"an hour's minimum merges films":     {timelineOf(0, 20, 20, 20), time.Hour, "[2 18:00-18:40] p2"},
		"no programs":                        {nil, five, ""},
		"no listing between short programs":  {noListingAt(timelineOf(0, 2, 2, 2), 1), five, "[2 18:00-18:06]"},
		"no listing after a run":             {noListingAt(timelineOf(0, 2, 2, 2, 10), 2), five, "[2 18:00-18:04] p2 p3"},
		"no listing after a lone program":    {noListingAt(timelineOf(0, 10, 2, 2, 10), 2), five, "p0 p1 p2 p3"},
		"no listing before a run":            {noListingAt(timelineOf(0, 2, 2, 2), 0), five, "p0 [2 18:02-18:06]"},
		"no listing over the half hour":      {noListingAt(timelineOf(26*time.Minute, 2, 4, 2), 1), five, "p0 p1 p2"},
	} {
		if got := entryLine(guideEntries(c.slots, c.minimum)); got != c.want {
			t.Errorf("%s: %s; want %s", name, got, c.want)
		}
	}
}

// TestGuideBlocksOfAnAllClipsChannelAreBounded pins the channel that is one
// endless run: a day of one-minute clips is forty-eight blocks of thirty,
// each on a half-hour, and with clips of seven minutes under an hour's
// minimum no block is longer than the cadence plus one program.
func TestGuideBlocksOfAnAllClipsChannelAreBounded(t *testing.T) {
	minutes := make([]float64, 24*60)
	for i := range minutes {
		minutes[i] = 1
	}
	entries := guideEntries(timelineOf(0, minutes...), 5*time.Minute)
	if len(entries) != 48 {
		t.Fatalf("a day of one-minute clips is %d entries, want 48 blocks", len(entries))
	}
	for _, entry := range entries {
		if entry.programs != 30 || entry.endAt.Sub(entry.startAt) != guideBlockCadence || entry.startAt.Minute()%30 != 0 {
			t.Fatalf("block %s-%s of %d; want thirty clips from a half-hour mark", entry.startAt, entry.endAt, entry.programs)
		}
	}
	sevens := make([]float64, 200)
	for i := range sevens {
		sevens[i] = 7
	}
	for _, entry := range guideEntries(timelineOf(3*time.Minute, sevens...), time.Hour) {
		if length := entry.endAt.Sub(entry.startAt); length > guideBlockCadence+7*time.Minute {
			t.Errorf("a block of %d seven-minute clips is %s long; want at most the cadence and one program", entry.programs, length)
		}
	}
}

// TestChannelGuideMinimumIsBounded pins the setting's range.
func TestChannelGuideMinimumIsBounded(t *testing.T) {
	for _, seconds := range []int{0, 1, DefaultGuideMinSeconds, MaxGuideMinSeconds} {
		if err := ValidateChannel(Channel{Name: "Clips", GuideMinSeconds: seconds}); err != nil {
			t.Errorf("a minimum of %d seconds: %v, want it accepted", seconds, err)
		}
	}
	for _, seconds := range []int{-1, MaxGuideMinSeconds + 1} {
		field, ok := ValidateChannel(Channel{Name: "Clips", GuideMinSeconds: seconds}).(interface{ Unwrap() []error })
		if !ok || len(field.Unwrap()) != 1 || !strings.Contains(field.Unwrap()[0].Error(), "guide_min_duration_seconds") {
			t.Errorf("a minimum of %d seconds: %v, want it refused at guide_min_duration_seconds", seconds, ValidateChannel(Channel{Name: "Clips", GuideMinSeconds: seconds}))
		}
	}
}

// TestGuideBlocksAreCutAtHalfHoursBeforeTheEpoch pins the cut for instants
// before 1970, where dividing the Unix time would round toward zero and make
// the half-hour across midnight an hour long: clips from 23:40 on the last
// day of 1969 are cut at 00:00 as anywhere else.
func TestGuideBlocksAreCutAtHalfHoursBeforeTheEpoch(t *testing.T) {
	at := time.Date(1969, 12, 31, 23, 40, 0, 0, time.UTC)
	var slots []*Program
	for i := range 8 {
		slots = append(slots, &Program{ID: fmt.Sprintf("p%d", i), StartAt: at.Add(time.Duration(i) * 4 * time.Minute), EndAt: at.Add(time.Duration(i+1) * 4 * time.Minute)})
	}
	if got, want := entryLine(guideEntries(slots, 5*time.Minute)), "[5 23:40-00:00] [3 00:00-00:12]"; got != want {
		t.Errorf("clips across midnight of 1970: %s; want %s", got, want)
	}
}

// randomTimeline lays n programs from start: mostly under an hour, some up
// to four hours, some after a gap, some of a length that is exactly a common
// minimum, and with overlaps some that start before the one before ends.
func randomTimeline(r *rand.Rand, start time.Time, n int, overlaps bool) []Program {
	var out []Program
	at := start
	for i := range n {
		var length time.Duration
		switch r.IntN(10) {
		case 0:
			length = time.Duration(1+r.IntN(4*3600)) * time.Second
		case 1:
			at = at.Add(time.Duration(1+r.IntN(600)) * time.Second)
			length = time.Duration(1+r.IntN(300)) * time.Second
		default:
			length = time.Duration(1+r.IntN(3700)) * time.Second
		}
		if r.IntN(5) == 0 {
			length = time.Duration(r.IntN(3)+1) * 5 * time.Minute
		}
		from := at
		if overlaps && r.IntN(8) == 0 && len(out) > 0 {
			if from = at.Add(-time.Duration(1+r.IntN(120)) * time.Second); !from.After(out[len(out)-1].StartAt) {
				from = out[len(out)-1].StartAt.Add(time.Second)
			}
		}
		out = append(out, Program{ID: fmt.Sprintf("p%d", i), StartAt: from, EndAt: from.Add(length)})
		at = from.Add(length)
	}
	return out
}

// cellsThrough is the row a guide read lays out for [from, to) when the
// store returns the slots that overlap [readFrom, readTo), as ListPrograms
// does, written out for comparison.
func cellsThrough(slots []Program, hidden map[string]bool, minimum time.Duration, from, to, readFrom, readTo time.Time) string {
	var admitted []*Program
	for i := range slots {
		if slots[i].EndAt.After(readFrom) && slots[i].StartAt.Before(readTo) && !hidden[slots[i].ID] {
			admitted = append(admitted, &slots[i])
		}
	}
	var out strings.Builder
	for _, cell := range tileGuide(guideEntries(admitted, minimum), from, to) {
		span := cell.StartAt.Format("15:04:05.000") + "-" + cell.EndAt.Format("15:04:05.000")
		switch {
		case cell.Program != nil:
			fmt.Fprintf(&out, "[%s %s] ", cell.Program.ID, span)
		case cell.Block != nil:
			fmt.Fprintf(&out, "[%d %s of %s-%s] ", cell.Block.Programs, span, cell.Block.StartAt.Format("15:04:05"), cell.Block.EndAt.Format("15:04:05"))
		default:
			fmt.Fprintf(&out, "[-- %s] ", span)
		}
	}
	return out.String()
}

// TestGuideBlocksAreTheSameThroughAnyWindow pins that the stretch a guide
// read takes (guideBlockRead) is enough: for random timelines with gaps,
// hidden programs, programs of exactly the minimum and overlapping programs,
// random minimums up to the largest, and random windows that start on any
// millisecond, the row laid out from the slots of that stretch is the row
// laid out from the whole timeline. It holds when the read is sized by the
// channel's own minimum, which is the least a page reads for it, and when it
// is sized by a larger minimum of another channel on the page. A stretch one
// cadence period shorter fails it, which is what says the test can fail.
func TestGuideBlocksAreTheSameThroughAnyWindow(t *testing.T) {
	const timelines = 1500
	short := 0
	for _, overlaps := range []bool{false, true} {
		r := rand.New(rand.NewPCG(1, 2))
		for range timelines {
			base := time.Date(2026, 3, 29, 0, 0, 0, 0, time.UTC).Add(time.Duration(r.IntN(3600)) * time.Second)
			slots := randomTimeline(r, base, 300, overlaps)
			hidden := map[string]bool{}
			for _, slot := range slots {
				if r.IntN(12) == 0 {
					hidden[slot.ID] = true
				}
			}
			minimum := []time.Duration{0, 5 * time.Minute, 10 * time.Minute, MaxGuideMinSeconds * time.Second,
				time.Duration(1+r.IntN(MaxGuideMinSeconds)) * time.Second}[r.IntN(5)]
			from := base.Add(time.Duration(r.Int64N(int64(slots[len(slots)-1].EndAt.Sub(base))))).Truncate(time.Millisecond)
			to := from.Add(time.Duration(1 + r.Int64N(int64(6*time.Hour))))
			whole := cellsThrough(slots, hidden, minimum, from, to, slots[0].StartAt, slots[len(slots)-1].EndAt.Add(time.Second))
			for name, largest := range map[string]time.Duration{"its own minimum": minimum, "the page's larger minimum": minimum + time.Duration(r.IntN(900))*time.Second} {
				readFrom, readTo := guideBlockRead(from, to, largest)
				if got := cellsThrough(slots, hidden, minimum, from, to, readFrom, readTo); got != whole {
					t.Fatalf("overlaps %v, minimum %s, read sized by %s, window %s to %s:\n got  %s\n want %s", overlaps, minimum, name, from, to, got, whole)
				}
			}
			if minimum > 0 {
				readFrom, readTo := guideBlockRead(from, to, minimum)
				if cellsThrough(slots, hidden, minimum, from, to, readFrom.Add(guideBlockCadence), readTo) != whole {
					short++
				}
			}
		}
	}
	if short == 0 {
		t.Errorf("a read one cadence period shorter gave the same rows for every timeline: the test does not hold the bound")
	}
}
