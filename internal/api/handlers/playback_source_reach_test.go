package handlers

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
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

// With the requested version on an offline drive, a start that leaves the
// version to the server plays the one on a healthy drive, and marks nothing
// missing.
func TestStartPlaybackV2PlaysAnotherVersionWhenRequestedOneIsOutOfReach(t *testing.T) {
	offline := filepath.Join(t.TempDir(), "unmounted")
	source := v3HandlerFixtureFile(t)
	alternate := lowerAlternateFileV3(source)
	source.FilePath = filepath.Join(offline, "Movie", "movie.mp4")

	marker := &recordingMissingMarker{roots: []string{offline}}
	handler := newKeyedPlaybackHandler(playback.NewSessionManager(0, 0), mapPlaybackFileResolver{files: map[int]*models.MediaFile{source.ID: source, alternate.ID: alternate}})
	handler.FileVersionFetcher = testPlaybackFileVersionFetcher{byContent: map[string][]*models.MediaFile{source.ContentID: {source, alternate}}}
	handler.SettingsRepo = &mutablePlaybackSettingsV3{values: map[string]string{}}
	handler.ItemAccess = allowAllPlaybackItemAccess{}
	handler.MissingMarker = marker

	response := startPlaybackDecisionV2(t, handler, marshalV3StartRequest(t, v3HandlerStartRequest()))

	plan := response.PlaybackPlan
	if plan == nil || plan.EffectiveMediaFileID != alternate.ID || plan.RequestedMediaFileID != source.ID {
		t.Fatalf("terminal = %#v, plan = %#v, want version %d in place of %d", response.Terminal, plan, alternate.ID, source.ID)
	}
	if len(marker.ids) != 0 {
		t.Fatalf("marked ids = %v, want none", marker.ids)
	}
}
