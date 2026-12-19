package scanner

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestClassifyExtraPathScopedBelowSymlinkedSeason(t *testing.T) {
	// The library walk follows directory symlinks, so a show whose only
	// season folder is a symlink still owns its Extras/ dir when a subtree
	// scan covers just that dir.
	root := t.TempDir()
	show := filepath.Join(root, "tv", "Show (2020)")
	extras := filepath.Join(show, "Extras")
	realSeason := filepath.Join(root, "elsewhere", "Season 01")
	writeTestFile(t, filepath.Join(realSeason, "Show S01E01.mkv"), "media")
	writeTestFile(t, filepath.Join(extras, "making-of.mkv"), "media")
	if err := os.Symlink(realSeason, filepath.Join(show, "Season 01")); err != nil {
		t.Skipf("symlinks unsupported: %v", err)
	}

	path := filepath.Join(extras, "making-of.mkv")
	if _, found := partitionExtraPaths([]string{path}, "series", []string{filepath.Join(root, "tv")}, []string{extras}); len(found) != 1 {
		t.Fatalf("extra under a show with a symlinked season was not classified")
	}
}

func TestFlatLibraryStemExclusions(t *testing.T) {
	dir := t.TempDir()
	var extras []extraCandidate
	for i := 9999; i >= 0; i-- {
		extras = append(extras, extraCandidate{Path: filepath.Join(dir, fmt.Sprintf("Film %04d.trailer.mkv", i))})
	}
	base := filepath.Join(dir, "Film 1234")
	extras = append(extras, extraCandidate{Path: base + ".1080p.extra.mkv"})
	paths := extraPathsByLookupDir(extras)[dir]
	want := []string{base + ".1080p.extra.mkv", base + ".trailer.mkv"}
	if got := stemExclusions(paths, base); !slices.Equal(got, want) {
		t.Fatalf("got %d exclusions, want just %v", len(got), want)
	}
	if stemExclusions(nil, base) == nil {
		t.Fatal("a missing batch must not exclude all movies in PostgreSQL")
	}
	if got := stemExclusions(paths, filepath.Join(dir, "Other")); got == nil || len(got) != 0 {
		t.Fatal("a stem with no dotted extras needs an empty PostgreSQL array")
	}
}
