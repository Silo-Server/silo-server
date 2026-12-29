package naming

import (
	"reflect"
	"testing"
)

// An assignment carries what root inference read from the path. The later steps
// must get the same answers from it as from reading the path again.
func TestAssignmentParseMatchesFreshParse(t *testing.T) {
	paths := []string{
		"/m/tv/Show (2001)/Season 01/Show (2001) - S01E01 - Pilot.mkv",
		"/m/tv/Show (2001)/Season 01/Show - S01E02-E03.mkv",
		"/m/tv/Show {tvdb-81189}/Specials/Show - S00E01 cd2.mkv",
		"/m/tv/Show/Show 2024-04-24.mkv",
		"/m/tv/Show - S01E01.mkv",
		"/m/Movie (1999)/Movie (1999) {edition-Director's Cut}.mkv",
		"/m/Movie Extended Edition (1999)/Movie.1999.2160p.mkv",
		"/m/Movie (1999) [tmdbid-12]/Other.Name.2003.Part.2.mkv",
		"/m/Movie.1999.mkv",
		"/m/Show tt1375666/Show 2024-04-24/Show 2024-04-24.mp4", // The root lies above the file's folder.
		"/m/B\U0010fee5rd (2010)/B\U0010fee5rd (2010) cd1.mkv",  // Not UTF-8 on disk.
		"/elsewhere/Movie (1999)/Movie (1999).mkv",
	}
	for _, libraryType := range []string{"series", "movies", "mixed"} {
		for _, path := range paths {
			carried := NewRootInference(libraryType, "/m", "/m/tv").Add(path)
			fresh := carried
			fresh.parse = nil
			if got, want := InferGroupIdentity(path, libraryType, carried), InferGroupIdentity(path, libraryType, fresh); !reflect.DeepEqual(got, want) {
				t.Errorf("%s %s: group\n got %+v\nwant %+v", libraryType, path, got, want)
			}
			if got, want := carried.VariantHints(path, libraryType), ParseVariantHints(path, libraryType, "/m", "/m/tv"); !reflect.DeepEqual(got, want) {
				t.Errorf("%s %s: versions\n got %+v\nwant %+v", libraryType, path, got, want)
			}
		}
	}
	// It answers only for its own path, library type and library folder.
	assignment := NewRootInference("series", "/m/tv").Add(paths[0])
	moved := assignment
	moved.LibraryRootPath = "/m/tv/Show (2001)"
	if moved.parseOf(paths[0], "series") != nil {
		t.Error("the parse answers for another library folder")
	}
	if assignment.parseOf(paths[1], "series") != nil || assignment.parseOf(paths[0], "movies") != nil || assignment.parseOf(paths[0], "tvshows") == nil {
		t.Error("the parse answers for another path or library type, or not for its own")
	}
}
