package scanner

import (
	"os"
	"path/filepath"
	"sort"
	"testing"
)

func writeTestFile(t *testing.T, path string, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func collectTestFilePaths(t *testing.T, root string, libraryType string) []string {
	t.Helper()
	files, walkFailures, err := collectLogicalFilePaths(t.Context(), []string{root}, libraryType, nil)
	if err != nil {
		t.Fatalf("collect logical paths: %v", err)
	}
	if len(walkFailures) != 0 {
		t.Fatalf("walkFailures = %v, want none for a fully readable tree", walkFailures)
	}
	sort.Strings(files)
	return files
}

func assertFilePaths(t *testing.T, got []string, root string, wantRel []string) {
	t.Helper()
	want := make([]string, 0, len(wantRel))
	for _, rel := range wantRel {
		want = append(want, filepath.Join(root, rel))
	}
	sort.Strings(want)
	if len(got) != len(want) {
		t.Fatalf("files = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("files[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestLibraryRootSkipped(t *testing.T) {
	t.Parallel()

	type rootCase struct {
		name    string
		setup   func(root string)
		want    bool
		wantErr bool
	}
	cases := []rootCase{
		{"no ignore files", func(string) {}, false, false},
		{"empty .ignore", func(root string) { writeTestFile(t, filepath.Join(root, ".ignore"), "") }, true, false},
		{".ignore with patterns", func(root string) { writeTestFile(t, filepath.Join(root, ".ignore"), ".downloads\n") }, false, false},
		{".nomedia", func(root string) { writeTestFile(t, filepath.Join(root, ".nomedia"), "") }, true, false},
		{".ignore directory", func(root string) { writeTestFile(t, filepath.Join(root, ".ignore", "x"), "") }, false, false},
	}
	if os.Geteuid() != 0 { // permission bits do not deny root
		cases = append(cases, rootCase{"unreadable .ignore", func(root string) {
			writeTestFile(t, filepath.Join(root, ".ignore"), "")
			if err := os.Chmod(filepath.Join(root, ".ignore"), 0o000); err != nil {
				t.Fatal(err)
			}
		}, false, true})
	}
	for _, tc := range cases {
		root := t.TempDir()
		tc.setup(root)
		got, err := libraryRootSkipped(root)
		if got != tc.want || (err != nil) != tc.wantErr {
			t.Errorf("%s: libraryRootSkipped = %v, %v; want %v, error %v", tc.name, got, err, tc.want, tc.wantErr)
		}
	}
}

// A library root nested inside another is walked by a full scan as an
// ordinary folder of the outer root, so the outer root's ignore files apply
// below it. Scoped walks, which subtree and Autoscan scans use, and the
// ebook full scan, which walks every configured root, must agree, or a
// folder the outer ignore file excludes is imported and then retired again.
func TestOuterRootIgnoreRulesApplyBelowANestedRoot(t *testing.T) {
	t.Parallel()

	lib := t.TempDir()
	nested := filepath.Join(lib, "nested")
	writeTestFile(t, filepath.Join(lib, ".siloignore"), "nested/Excluded*\n")
	writeTestFile(t, filepath.Join(nested, "Excluded Movie (2024)", "Excluded Movie (2024).mkv"), "test")
	writeTestFile(t, filepath.Join(nested, "Kept (2024)", "Kept (2024).mkv"), "test")
	writeTestFile(t, filepath.Join(nested, "Excluded Book.epub"), "test")
	writeTestFile(t, filepath.Join(nested, "Kept Book.epub"), "test")
	roots := []string{nested, lib}

	full, failures, err := collectLogicalFilePaths(t.Context(), compactScanRoots(roots), "movies", roots)
	if err != nil || len(failures) != 0 {
		t.Fatalf("full walk: %v, failures: %v", err, failures)
	}
	sort.Strings(full)
	assertFilePaths(t, full, lib, []string{"nested/Kept (2024)/Kept (2024).mkv"})

	for scope, want := range map[string][]string{
		nested: {"nested/Kept (2024)/Kept (2024).mkv"},
		filepath.Join(nested, "Excluded Movie (2024)"): nil,
	} {
		files, failures, err := collectLogicalFilePaths(t.Context(), []string{scope}, "movies", roots)
		if err != nil || len(failures) != 0 {
			t.Fatalf("scoped walk of %s: %v, failures: %v", scope, err, failures)
		}
		sort.Strings(files)
		assertFilePaths(t, files, lib, want)
	}

	scans, err := collectEbookRootScans(t.Context(), 1, roots, roots)
	if err != nil {
		t.Fatalf("ebook scan: %v", err)
	}
	var books []string
	for _, scan := range scans {
		books = append(books, scan.files...)
	}
	sort.Strings(books)
	assertFilePaths(t, books, lib, []string{"nested/Kept Book.epub"})

	// An explicit single-file scan (ScanFile) still ignores ignore files.
	excludedBook := filepath.Join(nested, "Excluded Book.epub")
	scans, err = collectEbookRootScans(t.Context(), 1, []string{excludedBook}, roots)
	if err != nil || len(scans) != 1 || len(scans[0].files) != 1 || scans[0].files[0] != excludedBook {
		t.Fatalf("explicit ebook file scan = %+v, %v; want %s", scans, err, excludedBook)
	}
}

// TestIgnoreFilePatternsAtLibraryRootSkipOnlyMatches reproduces a production
// layout: every library root holds an .ignore listing download and recycle
// folders. Only those folders may be skipped, never the root's media, for a
// full walk or a scoped walk beneath the root.
func TestIgnoreFilePatternsAtLibraryRootSkipOnlyMatches(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	writeTestFile(t, filepath.Join(root, ".ignore"), ".recyclebin\n.downloads\n.inbound\nincoming\n")
	writeTestFile(t, filepath.Join(root, "Show", "Season 01", "Episode 01.mkv"), "test")
	writeTestFile(t, filepath.Join(root, "Show", "incoming", "Episode 02.mkv"), "test")
	writeTestFile(t, filepath.Join(root, "incoming", "Other", "Episode 01.mkv"), "test")

	files := collectTestFilePaths(t, root, "series")
	assertFilePaths(t, files, root, []string{"Show/Season 01/Episode 01.mkv"})

	scope := filepath.Join(root, "Show", "Season 01")
	files, walkFailures, err := collectLogicalFilePaths(t.Context(), []string{scope}, "series", []string{root})
	if err != nil || len(walkFailures) != 0 {
		t.Fatalf("scoped walk: %v, failures: %v", err, walkFailures)
	}
	assertFilePaths(t, files, root, []string{"Show/Season 01/Episode 01.mkv"})
	if skipped, err := libraryRootSkipped(root); err != nil || skipped {
		t.Fatalf("a root .ignore with patterns must not skip the root: skipped=%v err=%v", skipped, err)
	}
}

// Hidden files are skipped like hidden directories: macOS writes an
// AppleDouble "._" file beside every file it copies to a network share, with
// the same extension. __MACOSX folders, left by unzipping a macOS archive,
// are skipped too.
func TestHiddenFilesAreSkipped(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ libraryType, ext string }{
		{"movies", ".mkv"},
		{"ebooks", ".epub"},
	} {
		root := t.TempDir()
		writeTestFile(t, filepath.Join(root, "Alpha (2020)", "Alpha (2020)"+tc.ext), "x")
		writeTestFile(t, filepath.Join(root, "Alpha (2020)", "._Alpha (2020)"+tc.ext), "x")
		writeTestFile(t, filepath.Join(root, ".Beta (2021)"+tc.ext), "x")
		writeTestFile(t, filepath.Join(root, "__MACOSX", "Gamma (2022)", "Gamma (2022)"+tc.ext), "x")

		assertFilePaths(t, collectTestFilePaths(t, root, tc.libraryType), root, []string{
			"Alpha (2020)/Alpha (2020)" + tc.ext,
		})
	}
}
