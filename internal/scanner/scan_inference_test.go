package scanner

import (
	"maps"
	"reflect"
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/models"
)

// batchedInference runs paths through the batch-at-a-time inference a full
// scan uses and returns its results with every batch's assignments.
func batchedInference(
	paths []string,
	batchSize int,
	libraryType string,
	folderID int,
	identityOverrides *identityOverrideSet,
	libraryRoots ...string,
) ([]RootObservation, map[string]fileRootAssignment, groupInferenceResult) {
	roots := newScanRootInference(libraryType, libraryRoots...)
	groups := newScanGroupInference(libraryType, folderID, identityOverrides)
	rootAssignments := map[string]fileRootAssignment{}
	groupAssignments := map[string]fileGroupAssignment{}
	for batch := range slices.Chunk(paths, batchSize) {
		batchRoots := roots.add(batch)
		maps.Copy(rootAssignments, batchRoots)
		maps.Copy(groupAssignments, groups.add(batch, batchRoots))
	}
	groupResult := groups.result()
	groupResult.Assignments = groupAssignments
	return roots.observations(), rootAssignments, groupResult
}

// A full scan infers roots and groups a batch of files at a time. Groups,
// observed locations and library-root series span batches, so whatever the
// batch size the snapshots must equal the ones a single pass over every file
// produces: file counts, the first file's sample and identity, ambiguity, the
// primary location and the evidence.
//
// The single pass and the batches share one implementation, so this checks
// that splitting the files does not change the result; the other inference
// tests pin what the snapshots hold.
func TestBatchedInferenceMatchesSinglePass(t *testing.T) {
	t.Parallel()

	const libraryRoot = "/lib"
	for _, tc := range []struct {
		name        string
		libraryType string
		paths       []string
	}{
		{
			name:        "series",
			libraryType: "series",
			paths: []string{
				// One show split across two top-level folders by the same tag.
				"/lib/Alpha (2019) [tvdb-81189]/Season 01/Alpha - S01E01.mkv",
				"/lib/Alpha (2019) [tvdb-81189]/Season 01/Alpha - S01E02.mkv",
				"/lib/Beta/Season 01/Beta - S01E01.mkv",
				"/lib/Beta/Season 01/Beta - S01E02-E03.mkv",
				"/lib/Beta/random.mkv",
				"/lib/Alpha S2 [tvdb-81189]/Season 02/Alpha - S02E01.mkv",
				"/lib/Alpha S2 [tvdb-81189]/Season 02/Alpha - S02E02.mkv",
				// Season folders directly under the library root make the
				// library root itself a series root.
				"/lib/Season 01/Loose - S01E01.mkv",
				"/lib/Gamma (2020)/Gamma (2020) - S01E01.mkv",
				"/lib/Season 02/Loose - S02E01.mkv",
				"/lib/Loose - S03E01.mkv",
				"/lib/Zeta/Zeta - 2026-04-24.mkv",
				"/lib/Zeta/Specials/Zeta - S00E01.mkv",
			},
		},
		{
			name:        "movies",
			libraryType: "movies",
			paths: []string{
				"/lib/Blade Runner (1982) {edition-Director's Cut}.mp4",
				"/lib/Heat (1995)/Heat (1995) - part1.mkv",
				"/lib/Heat (1995)/Heat (1995) - part2.mkv",
				"/lib/Blade Runner (1982) {edition-Final Cut}.mp4",
				"/lib/Shelf A/Dune (2021) {tmdb-438631}/Dune (2021).mkv",
				"/lib/Mixed Bag/Alien (1979).mkv",
				"/lib/Mixed Bag/Aliens (1986).mkv",
				"/lib/Mixed Bag/Heat (1995) - 4K.mkv",
				"/lib/Shelf B/Dune (2021) {tmdb-438631}/Dune (2021) - 1080p.mkv",
				"/lib/Untitled/01.mkv",
				"/lib/Heat.1995.1080p.BluRay.x264-GRP/heat.mkv",
				"/lib/Dune (2021) [tmdb-438631].mkv",
			},
		},
		{
			name:        "mixed",
			libraryType: "mixed",
			paths: []string{
				"/lib/Alpha (2019)/Season 01/Alpha - S01E01.mkv",
				"/lib/Alpha (2019)/Alpha (2019).mkv",
				"/lib/Heat (1995)/Heat (1995).mkv",
				"/lib/Alpha (2019)/Season 02/Alpha - S02E01.mkv",
				"/lib/Heat (1995)/Heat - S01E01.mkv",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			identityOverrides := newIdentityOverrideSet([]models.MediaIdentityOverride{
				{Scope: models.IdentityOverrideScopeFile, FilePath: "/lib/Mixed Bag/Aliens (1986).mkv", ForcedTitle: "Aliens Special", ForcedYear: 1990},
				{Scope: models.IdentityOverrideScopeRoot, RootPath: "/lib/Zeta", ForcedTitle: "Zeta Forced", ForcedTvdbID: "9"},
			})

			singlePass := newScanRootInference(tc.libraryType, libraryRoot)
			wantAssignments := singlePass.add(tc.paths)
			wantRoots := singlePass.observations()
			wantGroups := inferGroupAssignments(tc.paths, tc.libraryType, 3, wantAssignments, identityOverrides)
			spanning := false
			for _, group := range wantGroups.ScannedGroups {
				spanning = spanning || group.ObservedFileCount > 1
			}
			if !spanning {
				t.Fatal("fixture has no group with more than one file")
			}

			for batchSize := 1; batchSize <= len(tc.paths); batchSize++ {
				gotRoots, gotAssignments, gotGroups := batchedInference(tc.paths, batchSize, tc.libraryType, 3, identityOverrides, libraryRoot)
				if !reflect.DeepEqual(gotRoots, wantRoots) || !reflect.DeepEqual(gotAssignments, wantAssignments) {
					t.Errorf("batch size %d: root inference differs\n got %+v\nwant %+v", batchSize, gotRoots, wantRoots)
				}
				if !reflect.DeepEqual(gotGroups, wantGroups) {
					t.Errorf("batch size %d: group inference differs\n got %+v\nwant %+v", batchSize, gotGroups, wantGroups)
				}
			}
		})
	}
}

// Classifying a stored episode as an extra clears its episode link.
func TestDatedEpisodeWithCodeIsNotAnExtra(t *testing.T) {
	for path, sibling := range map[string]string{
		"/tv/Sample Channel/Extras/2024-03-15 - Sample Series S2 - E1.mkv":   "/tv/Sample Channel/Sample Channel S01E01.mkv",
		"/tv/Kids/Shorts/Season 2024/2024-03-15 - Sample Series S2 - E1.mkv": "/tv/Kids/Kids S01E01.mkv",
	} {
		walked := []string{path, sibling}
		if extra, ok := newExtrasClassifier("series", []string{"/tv"}, []string{"/tv"}, walked).classify(path); ok {
			t.Errorf("%s is an extra: %+v", path, extra)
		}
	}
}
