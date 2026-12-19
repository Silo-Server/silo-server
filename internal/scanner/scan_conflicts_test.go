package scanner

import (
	"fmt"
	"testing"
)

// A stand-in reclaim that cannot tell whether the file is its row's leaves
// the walk unable to show that any held move was abandoned, like a failed
// candidate lookup, and the file's tallies must stay out of the snapshots.
func TestWriteConflictsTreatUndecidedStandInAsUnsettled(t *testing.T) {
	for _, err := range []error{
		fmt.Errorf("relinking moved file: %w", errStandInUndecided),
		fmt.Errorf("relinking moved file: %w", errMoveDiscoveryFailed),
	} {
		var c scanWriteConflicts
		c.record(err, "/library/Show", fileGroupAssignment{ObservedRootPath: "/library/Show/Season 1", ContentGroupKey: "show"})
		if !c.movesUnsettled || !c.locations["/library/Show/Season 1"] || !c.groups["show"] || !c.roots["/library/Show"] {
			t.Errorf("%v: unsettled=%v locations=%v groups=%v roots=%v", err, c.movesUnsettled, c.locations, c.groups, c.roots)
		}
	}
}
