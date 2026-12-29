package httpstream

import "slices"

// What a delivered response carried, for callers that judge playback progress
// by it. A media segment is named by its own index, zero or more.
const (
	// WholeStream is a direct or progressive response, which has no segments.
	WholeStream = -1
	// NotMedia is a playlist, an init segment or a sidecar. A player that is
	// playing fetches media too, so these show contact and never progress.
	NotMedia = -2
)

// recentSegmentWindow is how many distinct segment indices RecentSegments
// remembers. A loop over more segments than this still counts.
const recentSegmentWindow = 4

// RecentSegments tells media that advances a play from media a stuck player
// fetches again. Its zero value is ready to use.
type RecentSegments struct {
	indices [recentSegmentWindow]int
	count   int
}

// Progress records a delivery and reports whether it advances the play: any
// WholeStream, and a segment that is not among the last recentSegmentWindow
// distinct ones recorded. Sequential playback and a seek deliver a new index;
// the same few segments over again, or a second rendition of an index, do not.
func (r *RecentSegments) Progress(segment int) bool {
	if segment < 0 {
		return segment == WholeStream
	}
	if slices.Contains(r.indices[:r.count], segment) {
		return false
	}
	if r.count == recentSegmentWindow {
		copy(r.indices[:], r.indices[1:])
		r.count--
	}
	r.indices[r.count] = segment
	r.count++
	return true
}
