package intromarkers

import "math"

// Credits placed from audio or video start where the season's shared audio
// begins or the tail's picture changes, which is near the cut the release
// authored but rarely on it. When the file has chapters, a chapter boundary a
// few seconds before that start, or just after it, is usually that cut, titled
// or not. The reach was measured for credits on its own; retune it the same
// way rather than in step with the intro snap.
const (
	creditsChapterSnapBeforeSeconds = 5.0
	creditsChapterSnapAfterSeconds  = 2.0
)

// snapCreditsStartToChapter moves the start of credits placed from audio or
// video onto the nearest chapter boundary from creditsChapterSnapBeforeSeconds
// before it to creditsChapterSnapAfterSeconds after it. Credits the move would
// leave outside applyCreditsGuards keep the start they were placed with.
func snapCreditsStartToChapter(segment Segment, candidate Candidate, limits creditsLimits) Segment {
	start, nearest := segment.Start, math.Inf(1)
	for _, chapter := range candidate.Chapters {
		for _, boundary := range [2]float64{chapter.StartSeconds, chapter.EndSeconds} {
			delta := boundary - segment.Start
			inReach := delta >= -creditsChapterSnapBeforeSeconds && delta <= creditsChapterSnapAfterSeconds
			if boundary > 0 && inReach && math.Abs(delta) < nearest {
				start, nearest = boundary, math.Abs(delta)
			}
		}
	}
	if start == segment.Start {
		return segment
	}
	moved := segment
	moved.Start = start
	// The guards also refuse a start the move put at or after the end.
	if guarded, ok := applyCreditsGuards(moved, candidate, limits); ok {
		return guarded
	}
	return segment
}
