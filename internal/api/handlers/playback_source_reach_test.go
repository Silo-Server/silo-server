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

// A channel's schedule names one file. When the viewer can't play it, the start
// plays another version, and one that fills the slot before one that would end
// the program elsewhere. A version already over where the channel is can't join.
func TestStartPlaybackV2ChannelPlaysVersionThatFillsItsSlot(t *testing.T) {
	scheduled := v3HandlerFixtureFile(t)
	scheduled.Resolution = "2160p"
	scheduled.VideoTracks[0].Width, scheduled.VideoTracks[0].Height, scheduled.VideoTracks[0].Level = 3840, 2160, 51
	version := func(id, duration, bitrate int) *models.MediaFile {
		file := lowerAlternateFileV3(scheduled)
		file.ID, file.Duration, file.Bitrate = id, duration, bitrate
		return file
	}
	// The ordinary order tries the highest bitrate first.
	longer, shorter, sameLength := version(84, 4200, 9_000), version(85, 1200, 8_500), version(86, 3603, 8_000)

	for name, tc := range map[string]struct {
		origin   playback.PlayOriginV3
		versions []*models.MediaFile
		want     int
	}{
		"channel, same length":             {playback.PlayOriginTVV3, []*models.MediaFile{longer, shorter, sameLength}, sameLength.ID},
		"channel, only other lengths":      {playback.PlayOriginTVV3, []*models.MediaFile{shorter, longer}, longer.ID},
		"channel, over before it is tuned": {playback.PlayOriginTVV3, []*models.MediaFile{shorter}, 0},
		"library keeps its order":          {"", []*models.MediaFile{longer, shorter, sameLength}, longer.ID},
	} {
		t.Run(name, func(t *testing.T) {
			files := append([]*models.MediaFile{scheduled}, tc.versions...)
			byID := make(map[int]*models.MediaFile, len(files))
			for _, file := range files {
				byID[file.ID] = file
			}
			handler := newKeyedPlaybackHandler(playback.NewSessionManager(0, 0), mapPlaybackFileResolver{files: byID})
			handler.FileVersionFetcher = testPlaybackFileVersionFetcher{byContent: map[string][]*models.MediaFile{scheduled.ContentID: files}}
			handler.SettingsRepo = &mutablePlaybackSettingsV3{values: map[string]string{"transcode_enabled": "true", "allow_4k_transcode": "false"}}
			handler.ItemAccess = allowAllPlaybackItemAccess{}
			request := v3HandlerStartRequest()
			request.QualityPreference = playback.QualityAutoV3
			request.Origin = tc.origin
			request.ProgressPersistence = playback.ProgressPersistenceClientV3
			request.StartPosition = new(1800.0)
			request.ClientPlaybackContext.Deliveries[playback.DeliveryClassHLSV3] = playback.DeliveryCapabilityV3{
				Enabled: true, SupportedOnDevice: true, Containers: []string{"hls"},
				VideoCodecs: []string{"h264"}, AudioDecodeCodecs: []string{"aac"},
			}

			response := startPlaybackDecisionV2(t, handler, marshalV3StartRequest(t, request))

			got := 0
			if response.PlaybackPlan != nil {
				got = response.PlaybackPlan.EffectiveMediaFileID
			}
			if got != tc.want {
				t.Fatalf("played version %d, want %d; terminal = %#v", got, tc.want, response.Terminal)
			}
		})
	}
}
