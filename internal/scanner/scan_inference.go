package scanner

import (
	"github.com/Silo-Server/silo-server/internal/fspath"
	"github.com/Silo-Server/silo-server/internal/naming"
)

// scanRootInference infers content roots for the files of one scan scope a
// batch at a time. add returns the assignments of the files it is given, which
// the caller keeps only while it processes that batch; the observations cover
// every file added, and equal the ones adding them all at once returns. Files must be added in walk order.
type scanRootInference struct {
	inference       *naming.RootInference
	fileTaggedRoots map[string]bool
}

func newScanRootInference(libraryType string, libraryRoots ...string) *scanRootInference {
	return &scanRootInference{
		inference:       naming.NewRootInference(libraryType, libraryRoots...),
		fileTaggedRoots: make(map[string]bool),
	}
}

func (a *scanRootInference) add(filePaths []string) map[string]fileRootAssignment {
	assignments := make(map[string]fileRootAssignment, len(filePaths))
	for _, rawPath := range filePaths {
		assignment := a.inference.Add(rawPath)
		assignments[fspath.Clean(rawPath)] = assignment
		if assignment.HasFileIDs {
			a.fileTaggedRoots[assignment.RootPath] = true
		}
	}
	return assignments
}

// observations returns the roots seen so far, ordered by root path.
func (a *scanRootInference) observations() []RootObservation {
	roots := a.inference.Roots()
	observations := make([]RootObservation, 0, len(roots))
	for _, root := range roots {
		observations = append(observations, observationFromRoot(root, a.fileTaggedRoots[root.RootPath]))
	}
	return observations
}
