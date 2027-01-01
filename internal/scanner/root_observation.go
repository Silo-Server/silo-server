package scanner

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"

	"github.com/Silo-Server/silo-server/internal/librarykind"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/naming"
	"github.com/Silo-Server/silo-server/internal/themesongs"
)

const (
	RootObservationReasonMatchable        = "matchable"
	RootObservationReasonMissingFolderIDs = "missing_folder_ids"

	// movieRootType is naming's inferred type for a movie root.
	movieRootType = "movie"
)

// RootObservation summarizes one scanned content root and whether it is
// eligible for scanner-driven matching. HasProviderIDs is true when the root
// folder's name carries provider IDs or, for a movie root, any of its files'
// names does.
type RootObservation struct {
	RootPath       string
	SampleFilePath string
	FileCount      int
	HasProviderIDs bool
	Reason         string
}

type fileRootAssignment = naming.RootAssignment

// skippedFileObservations turns the files a walk left out because of their type
// into observations. A disc's parts share one per folder. Any other file can be
// a title of its own, so it gets its own.
func skippedFileObservations(paths []string) []RootObservation {
	slices.Sort(paths)
	var observations []RootObservation
	index := make(map[[2]string]int)
	for _, path := range paths {
		reason := unsupportedVideoFileReason(path)
		key := [2]string{path, reason}
		if reason == models.SkippedFileDVDVOB || reason == models.SkippedFileDiscStream {
			key[0] = filepath.Dir(path)
		}
		i, ok := index[key]
		if !ok {
			i = len(observations)
			index[key] = i
			observations = append(observations, RootObservation{RootPath: path, SampleFilePath: path, Reason: reason})
		}
		observations[i].FileCount++
	}
	return observations
}

// ObserveRoot derives the logical content root for a media file path.
func ObserveRoot(filePath string, libraryType string, libraryRoots ...string) (RootObservation, bool) {
	assignment, ok := observeRootAssignment(filePath, libraryType, libraryRoots...)
	if !ok {
		return RootObservation{}, false
	}
	return observationFromAssignment(assignment), true
}

// observedRootFileLister lists the cataloged files of one observed root.
type observedRootFileLister interface {
	ListByObservedRootPath(ctx context.Context, folderID int, observedRootPath string) ([]*models.MediaFile, error)
}

// ObserveFileRoot is ObserveRoot for a single-file scan. A full scan counts a
// movie root as tagged when any of its files' names carries a provider tag, so
// an untagged file also consults the root's cataloged siblings. Otherwise a
// newly added untagged version would re-flag a root the full scan cleared.
func (s *Scanner) ObserveFileRoot(ctx context.Context, folderID int, filePath, libraryType string, libraryRoots ...string) (RootObservation, bool, error) {
	var lister observedRootFileLister
	if s != nil && s.fileRepo != nil {
		lister = s.fileRepo
	}
	return observeFileRoot(ctx, lister, folderID, filePath, libraryType, libraryRoots...)
}

func observeFileRoot(
	ctx context.Context,
	lister observedRootFileLister,
	folderID int,
	filePath, libraryType string,
	libraryRoots ...string,
) (RootObservation, bool, error) {
	assignment, ok := observeRootAssignment(filePath, libraryType, libraryRoots...)
	if !ok {
		return RootObservation{}, false, nil
	}
	observation := observationFromAssignment(assignment)
	if observation.HasProviderIDs || assignment.InferredType != movieRootType || lister == nil {
		return observation, true, nil
	}
	siblings, err := lister.ListByObservedRootPath(ctx, folderID, assignment.RootPath)
	if err != nil {
		return RootObservation{}, false, fmt.Errorf("listing files of root %q: %w", assignment.RootPath, err)
	}
	if naming.AnyFileNameHasProviderTag(siblings) {
		observation = newRootObservation(observation.RootPath, observation.SampleFilePath, observation.FileCount, true)
	}
	return observation, true, nil
}

func observeRootAssignment(filePath string, libraryType string, libraryRoots ...string) (fileRootAssignment, bool) {
	kind := librarykind.Of(libraryType)
	if kind.Movie || kind.TV || kind.Mixed {
		if _, theme := themesongs.OwnerDirectory(filePath); theme {
			return fileRootAssignment{}, false
		}
	}
	return naming.NewRootInference(libraryType, libraryRoots...).Add(filePath), true
}

// observationFromAssignment counts a file-name tag only for a movie file: a
// movie's tag identifies its root, but an episode's cannot vouch for the series.
func observationFromAssignment(assignment fileRootAssignment) RootObservation {
	return newRootObservation(
		assignment.RootPath,
		assignment.FilePath,
		1,
		assignment.HasFolderIDs || (assignment.HasFileIDs && assignment.InferredType == movieRootType),
	)
}

// observationFromRoot checks the root's final type, which depends on all of its
// files, so a root that ends up a movie counts its files' tags.
func observationFromRoot(root naming.RootSummary, fileTagged bool) RootObservation {
	hasProviderIDs := naming.ParseFolderIDs(filepath.Base(root.RootPath)) != nil ||
		(fileTagged && root.InferredType == movieRootType)
	return newRootObservation(root.RootPath, root.SampleFilePath, root.FileCount, hasProviderIDs)
}

func newRootObservation(rootPath, sampleFilePath string, fileCount int, hasProviderIDs bool) RootObservation {
	observation := RootObservation{
		RootPath:       rootPath,
		SampleFilePath: sampleFilePath,
		FileCount:      fileCount,
		HasProviderIDs: hasProviderIDs,
		Reason:         RootObservationReasonMissingFolderIDs,
	}
	if hasProviderIDs {
		observation.Reason = RootObservationReasonMatchable
	}
	return observation
}
