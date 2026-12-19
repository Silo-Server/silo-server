package scanner

import (
	"fmt"
	"slices"
	"testing"
)

// A file whose move cannot be settled keeps its tallies out of the
// snapshots. A failed lookup never learned its source, so the walk keeps
// every held move. An undecided stand-in knows its row and keeps only that.
func TestWriteConflictsKeepHeldSourcesForUnsettledMoves(t *testing.T) {
	group := fileGroupAssignment{ObservedRootPath: "/library/Show/Season 1", ContentGroupKey: "show"}
	for _, tc := range []struct {
		err       error
		unsettled bool
		source    string
	}{
		{fmt.Errorf("relinking moved file: %w", errMoveDiscoveryFailed), true, ""},
		{fmt.Errorf("relinking moved file: %w", &moveRecoveryError{source: "/library/Old/Show.mkv", err: errStandInUndecided}), false, "/library/Old/Show.mkv"},
	} {
		var c scanWriteConflicts
		c.record(tc.err, "/library/Show", group)
		if c.movesUnsettled != tc.unsettled || !c.locations[group.ObservedRootPath] || !c.groups["show"] || !c.roots["/library/Show"] {
			t.Errorf("%v: unsettled=%v locations=%v groups=%v roots=%v", tc.err, c.movesUnsettled, c.locations, c.groups, c.roots)
		}
		if tc.source != "" && !slices.Contains(c.moveSources, tc.source) {
			t.Errorf("%v: held source not protected: %v", tc.err, c.moveSources)
		}
	}
}
