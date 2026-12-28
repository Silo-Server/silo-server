package naming

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/Silo-Server/silo-server/internal/fspath"
)

// Names in a legacy 8-bit encoding reach naming as fspath-encoded paths.
// Titles come out as display text (the Latin-1 byte 0xe5 reads as "å"), and
// every path in the result keeps the encoding, so it still names the file.

func TestParseFilenameReadsLatin1MovieName(t *testing.T) {
	root := "/media/movies"
	path := fspath.Encode(root + "/B\xe5rd (2020)/B\xe5rd (2020) [Bluray-1080p].mkv")

	hints := ParseFilename(path, "movies", root)
	if hints.Title != "Bård" || hints.Year != 2020 {
		t.Fatalf("ParseFilename = %q (%d), want %q (2020)", hints.Title, hints.Year, "Bård")
	}

	assignments := inferTestRoots([]string{path}, "movies", root)
	assignment, ok := assignments[path]
	if !ok {
		t.Fatalf("no root assignment for %q: %+v", path, assignments)
	}
	if assignment.Title != "Bård" {
		t.Fatalf("assignment title = %q, want %q", assignment.Title, "Bård")
	}
	if want := fspath.Encode(root + "/B\xe5rd (2020)"); assignment.RootPath != want {
		t.Fatalf("assignment root = %q, want the encoded folder %q", assignment.RootPath, want)
	}

	group := InferGroupIdentity(path, "movies", assignment)
	if group.BaseTitle != "Bård" || group.BaseYear != 2020 {
		t.Fatalf("group title = %q (%d), want %q (2020)", group.BaseTitle, group.BaseYear, "Bård")
	}
	if group.State != "resolved" {
		t.Fatalf("group state = %q, want resolved: folder and file name agree", group.State)
	}
	if !utf8.ValidString(group.ContentGroupKey) {
		t.Fatalf("group key %q is not valid UTF-8", group.ContentGroupKey)
	}
	// The Latin-1 name and its UTF-8 spelling are the same title.
	utf8Path := root + "/Bård (2020)/Bård (2020) [WEBDL-1080p].mkv"
	utf8Assignments := inferTestRoots([]string{utf8Path}, "movies", root)
	if other := InferGroupIdentity(utf8Path, "movies", utf8Assignments[utf8Path]); other.ContentGroupKey != group.ContentGroupKey {
		t.Fatalf("group keys differ: %q vs %q", group.ContentGroupKey, other.ContentGroupKey)
	}
}

// An escaped byte must read as the letter it displays as wherever the
// heuristics look at letters, so a Latin-1 name classifies like its UTF-8
// spelling. "BåS01E01" has no episode boundary before the "S".
func TestLatin1NameClassifiesLikeUTF8(t *testing.T) {
	root := "/media/mixed"
	for _, name := range []string{"B\xe5S01E01.mkv", "Show/B\xe5S01E01.mkv", "Show (2020)/Show (2020) Bl\xe5S01E02.mkv", "Show (2020)/Season 01/Show\xe5S01E02 - Arrival.mkv"} {
		encoded := fspath.Encode(root + "/" + name)
		utf8Path := fspath.Display(encoded)

		got := ResolvePathContext(encoded, "mixed", root)
		want := ResolvePathContext(utf8Path, "mixed", root)
		if got.Type != want.Type || got.HasEpisodePattern != want.HasEpisodePattern || got.Title != want.Title {
			t.Fatalf("%q: ResolvePathContext = %s/%v/%q, UTF-8 spelling gives %s/%v/%q",
				utf8Path, got.Type, got.HasEpisodePattern, got.Title, want.Type, want.HasEpisodePattern, want.Title)
		}
		if got, want := EpisodeTitleSuffix(encoded, root), EpisodeTitleSuffix(utf8Path, root); got != want {
			t.Fatalf("%q: EpisodeTitleSuffix = %q, UTF-8 spelling gives %q", utf8Path, got, want)
		}
		if !strings.HasPrefix(encoded, got.RootPath) || fspath.Display(got.RootPath) != want.RootPath {
			t.Fatalf("%q: root = %q, want the encoded form of %q", utf8Path, got.RootPath, want.RootPath)
		}

		gotAssignments := inferTestRoots([]string{encoded}, "mixed", root)
		wantAssignments := inferTestRoots([]string{utf8Path}, "mixed", root)
		gotAssignment, wantAssignment := gotAssignments[encoded], wantAssignments[utf8Path]
		if gotAssignment.InferredType != wantAssignment.InferredType || gotAssignment.Title != wantAssignment.Title {
			t.Fatalf("%q: assignment = %s/%q, UTF-8 spelling gives %s/%q",
				utf8Path, gotAssignment.InferredType, gotAssignment.Title, wantAssignment.InferredType, wantAssignment.Title)
		}
		if gotAssignment.FilePath != encoded || !strings.HasPrefix(encoded, gotAssignment.RootPath) || fspath.Display(gotAssignment.RootPath) != wantAssignment.RootPath {
			t.Fatalf("%q: assignment paths = %q, %q; want encoded paths", utf8Path, gotAssignment.FilePath, gotAssignment.RootPath)
		}
	}
}
