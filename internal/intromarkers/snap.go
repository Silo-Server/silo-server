package intromarkers

import (
	"math"
	"sort"

	"github.com/Silo-Server/silo-server/internal/models"
)

// Chapter snapping.
//
// A comparison places an edge where the sound changes, which is usually a
// fraction of a second away from the cut the release itself carries: the last
// title card ends on a hard cut back to the story, and the roll starts on a
// cut. A skip a few seconds wide is no fault, but the frame an edge lands on is
// the one the player shows, and an intro that ends inside the last title card —
// or four seconds into the episode — reads as approximate.
//
// A release that ships chapters ships an authored cut list, so every chapter
// edge is a boundary the release states. An edge moves onto the nearest one
// when it already sits within snapChapterSeconds of it. Titles are not
// consulted: they are written in the release's own language, so a rule that
// reads English names the intro of an English release and nothing at all in a
// Japanese, German or Spanish one. The whole list is used instead.
const (
	// snapChapterSeconds is how near a placed edge must be to a chapter edge
	// before the chapter's bound replaces it.
	snapChapterSeconds = 5.0
	// snapShortestSeconds is the shortest intro snapping will leave behind.
	snapShortestSeconds = 5.0
)

// snapIntroToChapter moves an intro the comparison placed onto the nearest
// chapter edge, when one lies within snapChapterSeconds of it. Each edge moves
// on its own, so an edge no chapter reaches keeps the time the comparison gave
// it, and so does a move that would leave the intro outside the profile's
// duration bounds or below snapShortestSeconds.
//
// A start at zero stays at zero: the chapter that begins there is the first
// scene, not the opening, and zero is already the file's first frame.
func snapIntroToChapter(segment Segment, chapters []models.MediaChapter, profile matchProfile) Segment {
	if len(chapters) == 0 || segment.End <= segment.Start {
		return segment
	}
	edges := chapterEdges(chapters)
	start, end := segment.Start, segment.End
	if start > 0 {
		start = snapToNearestEdge(start, edges)
	}
	end = snapToNearestEdge(end, edges)
	if start == segment.Start && end == segment.End {
		return segment
	}
	if end-start < snapShortestSeconds {
		return segment
	}
	snapped := Segment{Start: start, End: end, Algorithm: segment.Algorithm, Confidence: segment.Confidence}
	if !validAdjustedSegment(snapped, profile) {
		return segment
	}
	return snapped
}

// snapCreditsStart moves a placed credits start onto the nearest chapter edge,
// when one lies within snapChapterSeconds of it. The move is kept only when the
// placement guards that accepted the original segment still accept it: snapping
// can shorten the roll or cross the tail window, and a marker the guards
// rejected must not be written.
func (a *Analyzer) snapCreditsStart(candidate Candidate, segment Segment, limits creditsLimits) Segment {
	if len(candidate.Chapters) == 0 || segment.Start <= 0 {
		return segment
	}
	start := snapToNearestEdge(segment.Start, chapterEdges(candidate.Chapters))
	if start == segment.Start || start >= segment.End {
		return segment
	}
	moved := segment
	moved.Start = start
	guarded, ok := applyCreditsGuards(moved, candidate, limits)
	if !ok || guarded.End <= guarded.Start {
		return segment
	}
	return guarded
}

// chapterEdges returns the edges an edge may move onto: every chapter start and
// end above the file's first frame, ascending.
func chapterEdges(chapters []models.MediaChapter) []float64 {
	edges := make([]float64, 0, 2*len(chapters))
	for _, chapter := range chapters {
		if chapter.StartSeconds > 0 {
			edges = append(edges, chapter.StartSeconds)
		}
		if chapter.EndSeconds > 0 {
			edges = append(edges, chapter.EndSeconds)
		}
	}
	sort.Float64s(edges)
	return edges
}

// snapToNearestEdge returns the edge nearest value when one lies within
// snapChapterSeconds, and value itself otherwise.
func snapToNearestEdge(value float64, edges []float64) float64 {
	best, bestDelta := value, math.Inf(1)
	for _, edge := range edges {
		delta := math.Abs(edge - value)
		if delta <= snapChapterSeconds && delta < bestDelta {
			best, bestDelta = edge, delta
		}
	}
	return best
}
