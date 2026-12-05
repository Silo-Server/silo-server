package scanner

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// Every reason has the message the scan log and the API show and the label
// the admin list shows.
func TestEveryUnsupportedReasonHasAMessageAndLabel(t *testing.T) {
	reasons := []string{UnsupportedReasonDiscStream}
	for _, reason := range unsupportedVideoExtensions {
		reasons = append(reasons, reason)
	}
	for _, reason := range reasons {
		if UnsupportedReasonMessage(reason) == "" || unsupportedReasonLabels[reason] == "" {
			t.Errorf("reason %q has message %q and label %q", reason, UnsupportedReasonMessage(reason), unsupportedReasonLabels[reason])
		}
	}
	if got := UnsupportedReasonMessage("unknown"); got != "" {
		t.Errorf("UnsupportedReasonMessage(unknown) = %q, want empty", got)
	}
}

func TestCollectLogicalFilePathsReportsUnsupportedFiles(t *testing.T) {
	root := t.TempDir()
	for _, rel := range []string{
		"Heat (1995)/Heat (1995).mkv",
		"Heat (1995)/Heat (1995).srt",
		"Ronin (1998)/VIDEO_TS/VIDEO_TS.VOB",
		"Ronin (1998)/VIDEO_TS/VTS_01_1.VOB",
		"Ronin (1998)/VIDEO_TS/VTS_01_0.IFO",
		"Thief (1981)/BDMV/STREAM/00000.m2ts",
		"Thief (1981)/Thief (1981).iso",
		"Manhunter (1986)/Manhunter (1986).rmvb",
	} {
		writeTestFile(t, filepath.Join(root, rel), "x")
	}

	for _, libraryType := range []string{"series", "movies"} {
		_, _, walk, err := collectLogicalFilePathsWithReport(t.Context(), []string{root}, libraryType, nil)
		if err != nil {
			t.Fatalf("%s: collect logical paths: %v", libraryType, err)
		}
		got := make([]string, 0, len(walk.unsupported))
		for _, file := range walk.unsupported {
			rel, err := filepath.Rel(root, file.Path)
			if err != nil {
				t.Fatalf("rel %s: %v", file.Path, err)
			}
			got = append(got, rel+" "+file.Reason)
		}
		sort.Strings(got)
		want := []string{
			"Manhunter (1986)/Manhunter (1986).rmvb " + UnsupportedReasonRealMedia,
			"Ronin (1998)/VIDEO_TS/VIDEO_TS.VOB " + UnsupportedReasonDVDVOB,
			"Ronin (1998)/VIDEO_TS/VTS_01_1.VOB " + UnsupportedReasonDVDVOB,
			"Thief (1981)/BDMV/STREAM/00000.m2ts " + UnsupportedReasonDiscStream,
			"Thief (1981)/Thief (1981).iso " + UnsupportedReasonDiscImage,
		}
		if strings.Join(got, "\n") != strings.Join(want, "\n") {
			t.Errorf("%s: unsupported files =\n%s\nwant\n%s", libraryType, strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
	}

	// Only video walks report video files they skip.
	for _, libraryType := range []string{"audiobooks", "ebooks"} {
		_, _, walk, err := collectLogicalFilePathsWithReport(t.Context(), []string{root}, libraryType, nil)
		if err != nil {
			t.Fatalf("%s: collect logical paths: %v", libraryType, err)
		}
		if len(walk.unsupported) != 0 {
			t.Errorf("%s: unsupported files = %v, want none", libraryType, walk.unsupported)
		}
	}
}

// A file the scanner ignores for another reason is not reported as skipped
// for its type.
func TestCollectLogicalFilePathsLeavesIgnoredFilesUnreported(t *testing.T) {
	root := t.TempDir()
	for _, rel := range []string{
		"Heat (1995)/Heat (1995).mkv",
		"Heat (1995)/._Heat (1995).mkv",
		"Heat (1995)/._Heat (1995).iso",
		"Heat (1995)/._VIDEO_TS.VOB",
		"Heat (1995)/BDMV/STREAM/._00000.m2ts",
		"Heat (1995)/Sample/Heat-sample.rmvb",
		"__MACOSX/Heat (1995)/Heat (1995).vob",
		"@eaDir/Heat.rmvb",
		"Skipped/.ignore",
		"Skipped/Heat.vob",
	} {
		writeTestFile(t, filepath.Join(root, rel), "")
	}

	_, _, walk, err := collectLogicalFilePathsWithReport(t.Context(), []string{root}, "movies", nil)
	if err != nil {
		t.Fatalf("collect logical paths: %v", err)
	}
	if len(walk.unsupported) != 0 {
		t.Errorf("unsupported files = %v, want none", walk.unsupported)
	}
}

// Parallel directory walks and alias reruns report every unsupported file
// exactly once under the winning (alphabetically first) logical path.
func TestCollectLogicalFilePathsParallelUnsupportedFilesAndAliasOrder(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(t.TempDir(), "SharedDisc")
	writeTestFile(t, filepath.Join(target, "VIDEO_TS", "VTS_01_1.VOB"), "x")
	writeTestFile(t, filepath.Join(target, "VIDEO_TS", "VTS_01_2.VOB"), "x")

	if err := os.Symlink(target, filepath.Join(root, "A-Alias")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := os.Symlink(target, filepath.Join(root, "Z-Alias")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	// Fan out across many subdirectories to exercise parallel walk workers.
	const dirs = 24
	for i := range dirs {
		writeTestFile(t, filepath.Join(root, fmt.Sprintf("Movie-%02d", i), fmt.Sprintf("Movie-%02d.iso", i)), "x")
	}

	for range 5 {
		_, failures, walk, err := collectLogicalFilePathsWithReport(t.Context(), []string{root}, "movies", []string{root})
		if err != nil || len(failures) != 0 {
			t.Fatalf("walk err=%v failures=%v", err, failures)
		}
		got := make([]string, 0, len(walk.unsupported))
		for _, f := range walk.unsupported {
			rel, err := filepath.Rel(root, f.Path)
			if err != nil {
				t.Fatalf("rel %s: %v", f.Path, err)
			}
			got = append(got, rel+" "+f.Reason)
		}
		want := make([]string, 0, dirs+2)
		want = append(want,
			"A-Alias/VIDEO_TS/VTS_01_1.VOB "+UnsupportedReasonDVDVOB,
			"A-Alias/VIDEO_TS/VTS_01_2.VOB "+UnsupportedReasonDVDVOB,
		)
		for i := range dirs {
			want = append(want, fmt.Sprintf("Movie-%02d/Movie-%02d.iso %s", i, i, UnsupportedReasonDiscImage))
		}
		if strings.Join(got, "\n") != strings.Join(want, "\n") {
			t.Fatalf("unsupported files =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
	}
}

// A search for the reason text an admin sees, its label or its explanation,
// finds the reason as a search for its code does.
func TestUnsupportedReasonsMatching(t *testing.T) {
	for _, tc := range []struct {
		search string
		want   []string
	}{
		{search: "Blu-ray or AVCHD folder", want: []string{UnsupportedReasonDiscStream}},
		{search: "dvd vob", want: []string{UnsupportedReasonDVDVOB}},
		{search: "Disc image", want: []string{UnsupportedReasonDiscImage}},
		{search: "disc_stream", want: []string{UnsupportedReasonDiscStream}},
		{search: "remux", want: []string{UnsupportedReasonDiscImage, UnsupportedReasonDiscStream, UnsupportedReasonDVDVOB}},
		{search: "Ronin", want: []string{}},
	} {
		if got := unsupportedReasonsMatching(tc.search); strings.Join(got, ",") != strings.Join(tc.want, ",") {
			t.Errorf("unsupportedReasonsMatching(%q) = %v, want %v", tc.search, got, tc.want)
		}
	}
}
