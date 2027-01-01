package epg

import (
	"slices"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// span is a stretch of a channel's timeline, start included and end not.
type span struct {
	start, end time.Time
}

func (s span) overlaps(o span) bool { return s.start.Before(o.end) && o.start.Before(s.end) }

// normalize makes one channel's programs a timeline: those that reach into
// [from, to), by start, the first of any start kept, at most
// livetv.MaxProgramsPerChannelDay starting in any 24 hours, and each cut at
// the next one's start so none overlap. One that no longer reaches into the
// window once cut is left out, so at most the first starts before from.
// capped counts the programs the per-day bound left out.
func normalize(programs []livetv.GuideProgram, from, to time.Time) (kept []livetv.GuideProgram, capped int) {
	inWindow := make([]livetv.GuideProgram, 0, len(programs))
	for _, p := range programs {
		if p.EndAt.After(from) && p.StartAt.Before(to) {
			inWindow = append(inWindow, p)
		}
	}
	slices.SortStableFunc(inWindow, func(a, b livetv.GuideProgram) int { return a.StartAt.Compare(b.StartAt) })
	var recent []time.Time
	for _, p := range inWindow {
		if n := len(kept); n > 0 && kept[n-1].StartAt.Equal(p.StartAt) {
			continue
		}
		dayAgo := p.StartAt.Add(-24 * time.Hour)
		for len(recent) > 0 && !recent[0].After(dayAgo) {
			recent = recent[1:]
		}
		if len(recent) >= livetv.MaxProgramsPerChannelDay {
			capped++
			continue
		}
		recent = append(recent, p.StartAt)
		kept = append(kept, p)
	}
	for i := 0; i+1 < len(kept); i++ {
		if kept[i].EndAt.After(kept[i+1].StartAt) {
			kept[i].EndAt = kept[i+1].StartAt
		}
	}
	for len(kept) > 0 && !kept[0].EndAt.After(from) {
		kept = kept[1:]
	}
	return kept, capped
}
