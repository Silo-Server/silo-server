package scanner

import (
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/models"
)

// A manual save of long movie credits (issue #5798) is written, while the same
// range from a provider is still dropped as misplaced.
func TestManualLongMovieCreditsAreWritten(t *testing.T) {
	const duration, start = 13691.0, 12038.0
	for _, tc := range []struct {
		source string
		want   bool
	}{
		{models.MarkerSourceManual, true},
		{models.MarkerSourcePlugin, false},
	} {
		state := markerMutationState{duration: duration, file: models.MediaFile{Duration: duration}}
		update := MarkerUpdate{
			CreditsStart: floatPtr(start), CreditsEnd: floatPtr(duration),
			Segments:      []models.MarkerSegment{{Kind: models.MarkerSegmentCredits, StartSeconds: start, EndSeconds: duration}},
			MarkersSource: tc.source,
		}
		if _, err := applyMarkerMutation(&update, markerSegmentFlags{}, &state, time.Now()); err != nil {
			t.Fatalf("%s: apply: %v", tc.source, err)
		}
		written := state.credits.start != nil && *state.credits.start == start && len(state.credits.ranges) == 1
		if written != tc.want {
			t.Errorf("%s credits at 3:20:38 of a 3:48:11 movie: written=%v (start=%v ranges=%v), want %v",
				tc.source, written, state.credits.start, state.credits.ranges, tc.want)
		}
	}
}
