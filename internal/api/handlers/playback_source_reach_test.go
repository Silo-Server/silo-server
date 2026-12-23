package handlers

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/models"
)

// Under a healthy library root, a symlink into a lost mount says nothing about
// the file, as for the scanner. A file deleted from a linked folder that is
// still there is marked missing.
func TestPreflightPlaybackFileKeepsFilesBehindDanglingLinks(t *testing.T) {
	root, share := t.TempDir(), t.TempDir()
	for link, target := range map[string]string{
		"file.mkv": filepath.Join(share, "unmounted", "file.mkv"),
		"Offline":  filepath.Join(share, "unmounted"),
		"Online":   share,
	} {
		if err := os.Symlink(target, filepath.Join(root, link)); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name, path string
		wantMarked []int
	}{
		{"the file is a dangling link", "file.mkv", nil},
		{"a folder above the file is a dangling link", "Offline/Show/Season 01/episode.mkv", nil},
		{"the linked folder is there without the file", "Online/Show/episode.mkv", []int{42}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			marker := &recordingMissingMarker{roots: []string{root}}
			err := preflightPlaybackFile(t.Context(), &models.MediaFile{ID: 42, FilePath: filepath.Join(root, tc.path)}, marker, nil)
			if !isPlaybackFileMissing(err) {
				t.Fatalf("preflight error = %v, want the file reported missing", err)
			}
			if !slices.Equal(marker.ids, tc.wantMarked) {
				t.Fatalf("marked ids = %v, want %v", marker.ids, tc.wantMarked)
			}
		})
	}
}
