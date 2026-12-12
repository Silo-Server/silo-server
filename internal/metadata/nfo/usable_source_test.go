package nfo

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// A sidecar path whose parent is a regular file makes Lstat fail with ENOTDIR,
// not "not found". The slot's walk must count it as a fault, so the slot reads
// as unknown and no library's art is taken for gone.
func TestUsableSourceCountsALstatFaultOtherThanNotFound(t *testing.T) {
	dir := t.TempDir()
	notADir := filepath.Join(dir, "file")
	if err := os.WriteFile(notADir, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	finder := newSidecarFinder(context.Background())
	mark := finder.faultMark()
	if got := finder.usableSource(filepath.Join(notADir, "poster.jpg")); got != "" {
		t.Fatalf("usableSource = %q, want none", got)
	}
	if !finder.faultedSince(mark) {
		t.Fatal("an Lstat failure other than not-found did not count as a fault")
	}

	mark = finder.faultMark()
	if got := finder.usableSource(filepath.Join(dir, "missing.jpg")); got != "" {
		t.Fatalf("usableSource = %q, want none", got)
	}
	if finder.faultedSince(mark) {
		t.Fatal("a file that is not there counted as a fault")
	}
}
