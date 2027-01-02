package epg

import (
	"fmt"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

func program(title string, start time.Time, minutes int) livetv.GuideProgram {
	return livetv.GuideProgram{ChannelKey: "a", Title: title, StartAt: start, EndAt: start.Add(time.Duration(minutes) * time.Minute)}
}

// TestNormalizeMakesATimeline pins how one channel's programs become rows:
// out of the window is left out, cut or not, the first of a start wins, an
// overlap is cut at the next start, and no 24 hours hold more than the
// per-day bound.
func TestNormalizeMakesATimeline(t *testing.T) {
	at := utc("2026-12-07T20:00:00Z")
	from, to := at.Add(-livetv.GuidePast), at.Add(livetv.GuideFuture)
	kept, capped := normalize([]livetv.GuideProgram{
		program("later", at.Add(time.Hour), 60),
		program("overlaps", at, 90),
		program("same start", at, 30),
		program("ended long ago", from.Add(-2*time.Hour), 60),
		program("cut before the window", from.Add(-time.Hour), 90),
		program("reaches into the window", from.Add(-30*time.Minute), 60),
		program("beyond", to, 60),
	}, from, to)
	var got []string
	for _, p := range kept {
		got = append(got, fmt.Sprintf("%s %s-%s", p.Title, p.StartAt.Format("15:04"), p.EndAt.Format("15:04")))
	}
	want := []string{"reaches into the window 19:30-20:30", "overlaps 20:00-21:00", "later 21:00-22:00"}
	if fmt.Sprint(got) != fmt.Sprint(want) || capped != 0 {
		t.Errorf("kept %v capped %d; want %v, none capped", got, capped, want)
	}

	var many []livetv.GuideProgram
	for i := range livetv.MaxProgramsPerChannelDay + 20 {
		many = append(many, program("short", at.Add(time.Duration(i)*time.Minute), 1))
	}
	kept, capped = normalize(many, from, to)
	if len(kept) != livetv.MaxProgramsPerChannelDay || capped != 20 {
		t.Errorf("one-minute programs: kept %d capped %d; want the per-day bound and the rest capped", len(kept), capped)
	}
}
