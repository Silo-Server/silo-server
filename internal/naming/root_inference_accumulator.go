package naming

import (
	"slices"
	"strings"

	"github.com/Silo-Server/silo-server/internal/fspath"
)

const rootTypeMovie = "movie"

// RootInference infers the content root of media files one file at a time and
// summarizes each root it has seen. A file's assignment depends only on its
// own path and the library roots, so a caller can add the files of a library
// in batches, keep each batch's assignments only while it needs them, and
// still get the same summaries as one pass over every file. Files must be
// added in walk order: a root's sample file is the first one added.
type RootInference struct {
	libraryType  string
	libraryRoots []string
	byRoot       map[string]*rootAggregate
}

// RootSummary describes one content root across every file added to it.
type RootSummary struct {
	RootPath       string
	SampleFilePath string
	FileCount      int
	InferredType   string
}

type rootAggregate struct {
	sampleFilePath       string
	seasonEvidenceCount  int
	episodeEvidenceCount int
	movieEvidenceCount   int
	movieTypeVotes       int
	seriesTypeVotes      int
}

// NewRootInference starts an inference for one library folder.
func NewRootInference(libraryType string, libraryRoots ...string) *RootInference {
	return &RootInference{
		libraryType:  libraryType,
		libraryRoots: libraryRoots,
		byRoot:       make(map[string]*rootAggregate),
	}
}

// Add infers the root of one file, counts the file toward that root and
// returns the file's assignment.
func (r *RootInference) Add(rawPath string) RootAssignment {
	cleanFilePath := fspath.Clean(rawPath)
	assignment := inferFileRootAssignment(cleanFilePath, r.libraryType, r.libraryRoots...)

	agg, found := r.byRoot[assignment.RootPath]
	if !found {
		agg = &rootAggregate{sampleFilePath: cleanFilePath}
		r.byRoot[assignment.RootPath] = agg
	}
	agg.seasonEvidenceCount += countIf(assignment.HasSeasonStructure)
	agg.episodeEvidenceCount += countIf(assignment.HasEpisodePattern)
	agg.movieEvidenceCount += countIf(assignment.HasMovieEvidence)
	if assignment.InferredType == seriesContentType {
		agg.seriesTypeVotes++
	} else {
		agg.movieTypeVotes++
	}
	return assignment
}

func countIf(condition bool) int {
	if condition {
		return 1
	}
	return 0
}

// Roots returns one summary per root seen so far, ordered by root path.
func (r *RootInference) Roots() []RootSummary {
	roots := make([]RootSummary, 0, len(r.byRoot))
	for rootPath, agg := range r.byRoot {
		roots = append(roots, RootSummary{
			RootPath:       rootPath,
			SampleFilePath: agg.sampleFilePath,
			FileCount:      agg.movieTypeVotes + agg.seriesTypeVotes,
			InferredType:   agg.inferredType(),
		})
	}
	slices.SortFunc(roots, func(a, b RootSummary) int { return strings.Compare(a.RootPath, b.RootPath) })
	return roots
}

func (agg *rootAggregate) inferredType() string {
	switch {
	case agg.seriesTypeVotes > 0 && agg.movieTypeVotes == 0:
		return seriesContentType
	case agg.movieTypeVotes > 0 && agg.seriesTypeVotes == 0:
		return rootTypeMovie
	case agg.seasonEvidenceCount > 0 || agg.episodeEvidenceCount > agg.movieEvidenceCount:
		return seriesContentType
	default:
		return rootTypeMovie
	}
}
