package scanner

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/models"
)

// saveNewLocations stores the observed locations of folders with new files
// before the scan processes any file. A title can be matched as soon as its
// first file is stored, and the match reads the artwork and NFO files of a
// folder only when the folder's location says that it holds that title alone.
// Without a location the match takes every image from the providers, and the
// check after the scan replaces them with the local ones.
//
// paths are all the scope's primary files, so a location counts every title in
// its folder, whichever of their files the workers reach first. added are the
// ones with no present row: a scan that finds none infers nothing twice.
// unread are the paths the walk could not read.
//
// A scan that fails or is canceled leaves the locations of files it never
// stored. The files it did store are matched all the same and need theirs.
func (s *Scanner) saveNewLocations(ctx context.Context, run *scopeRun, paths, added, unread []string, walkBegan time.Time) error {
	if s.locationRepo == nil {
		return nil
	}
	// A file known to hold no video never gets a row, so every scan finds it
	// added.
	added, err := s.withoutNoVideoFiles(ctx, run.folder, added)
	if err != nil || len(added) == 0 {
		return errUnlessCanceled(ctx, err)
	}
	folders := make(map[string]bool)
	for _, path := range added {
		folders[folderUnderScope(run.scope, path)] = true
	}
	roots := newScanRootInference(run.folder.Type, run.folder.Paths...)
	groups := newScanGroupInference(run.folder.Type, run.folder.ID, run.groups.identityOverrides)
	partial := false
	for chunk := range slices.Chunk(paths, s.fullScanBatchSize()) {
		// The scope's own location also counts the files loose in it, and any
		// folder can hold a file of it: a new loose file takes them all.
		batch := slices.Clone(chunk)
		if !folders[""] {
			batch = slices.DeleteFunc(batch, func(path string) bool { return !folders[folderUnderScope(run.scope, path)] })
		}
		partial = partial || len(batch) < len(chunk)
		batch, err := s.withoutNoVideoFiles(ctx, run.folder, batch)
		if err != nil {
			return errUnlessCanceled(ctx, err)
		}
		groups.add(batch, roots.add(batch))
	}
	inferred := groups.result()
	applyGroupOverrides(&inferred, run.groupOverrides)
	locations := inferred.Locations
	if partial {
		locations = slices.DeleteFunc(rowsWithinScope(locations, run.scope, observedLocationSnapshot.scopePath),
			func(l models.ObservedMediaLocation) bool { return l.ObservedRootPath == run.scope })
	}
	return errUnlessCanceled(ctx, s.locationRepo.SaveBeforeFiles(ctx, run.folder.ID, locations, unread, walkBegan))
}

// folderUnderScope returns the name of the folder directly under scope that
// path lies in, or "" for a file loose in the scope. All files of a location
// below the scope share it, because they lie in the location's folder.
func folderUnderScope(scope, path string) string {
	name, _, nested := strings.Cut(strings.TrimPrefix(strings.TrimPrefix(path, scope), "/"), "/")
	if !nested {
		return ""
	}
	return name
}
