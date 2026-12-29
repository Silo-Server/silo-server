package nfo

import (
	"os"
	"path/filepath"
	"testing"
)

func writeImageFile(t *testing.T, path string) {
	t.Helper()
	writeFile(t, path, "fake-image-bytes")
}

func TestGetImagesRejectsSymlinksAndNonRegularFiles(t *testing.T) {
	dir := t.TempDir()
	moviePath := filepath.Join(dir, "Film.mkv")
	writeImageFile(t, moviePath)
	target := filepath.Join(dir, "elsewhere.jpg")
	writeImageFile(t, target)
	if err := os.Symlink(target, filepath.Join(dir, "poster.jpg")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := os.Mkdir(filepath.Join(dir, "fanart.jpg"), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	images := discoverImages(t, "movie", moviePath, dir)
	if len(images) != 0 {
		t.Fatalf("expected symlinked/non-regular sidecars rejected, got %+v", images)
	}
}
