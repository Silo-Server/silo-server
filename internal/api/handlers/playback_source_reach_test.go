package handlers

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/events"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/scanner"
)

// A request can load the file before the library loses its root. The old
// library's storage check must not hide the new owner's file or notify clients.
func TestPlaybackPreflightKeepsTransferredFileDB(t *testing.T) {
	ctx := t.Context()
	pool := connectionTestPool(t)
	folder := func(name string) int {
		t.Helper()
		var id int
		if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name) VALUES ('movies', $1) RETURNING id`, name).Scan(&id); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = $1`, id) })
		return id
	}
	file := &models.MediaFile{MediaFolderID: folder("Kids"), FilePath: filepath.Join(t.TempDir(), "missing.mkv"), ContentID: "transferred-movie"}
	if err := pool.QueryRow(ctx, `INSERT INTO media_files (media_folder_id, file_path, content_id, file_size)
		VALUES ($1, $2, $3, 1024) RETURNING id`, file.MediaFolderID, file.FilePath, file.ContentID).Scan(&file.ID); err != nil {
		t.Fatal(err)
	}
	owner := folder("Movies")
	if _, err := pool.Exec(ctx, `UPDATE media_files SET media_folder_id = $1 WHERE id = $2`, owner, file.ID); err != nil {
		t.Fatal(err)
	}
	repo := scanner.NewFileRepository(pool)
	hub := events.NewHub("test", nil)
	updates, unsubscribe := hub.Subscribe()
	defer unsubscribe()
	if err := preflightPlaybackFile(ctx, file, repo, hub); !isPlaybackFileMissing(err) {
		t.Fatalf("preflight error = %v, want missing", err)
	}
	current, err := repo.GetByID(ctx, file.ID)
	if err != nil {
		t.Fatal(err)
	}
	if current.MediaFolderID != owner || current.MissingSince != nil {
		t.Errorf("transferred file in library %d, missing since %v, want present in %d", current.MediaFolderID, current.MissingSince, owner)
	}
	select {
	case <-updates:
		t.Error("stale playback request published a catalog update")
	default:
	}

	// A fresh check by the current owner can still mark the same path missing.
	if err := preflightPlaybackFile(ctx, current, repo, hub); !isPlaybackFileMissing(err) {
		t.Fatalf("current owner's preflight error = %v, want missing", err)
	}
	if stored, err := repo.GetByID(ctx, file.ID); err != nil || stored.MissingSince == nil {
		t.Fatalf("current owner did not mark the file missing: %v", err)
	}
	select {
	case <-updates:
	default:
		t.Error("current owner's playback request did not publish a catalog update")
	}
}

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
// plays another version, and one that fills the slot before one of another
// length, which ends with the slot. One that keeps the viewer's subtitle comes
// before both. A replan keeps the picture where it is.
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
	scheduled.SubtitleTracks = []models.SubtitleTrack{{Codec: "subrip", Language: "eng"}}
	longer, shorter, sameLength := version(84, 4200, 9_000), version(85, 3000, 8_500), version(86, 3603, 8_000)
	sameLength.SubtitleTracks = nil

	for name, tc := range map[string]struct {
		origin   playback.PlayOriginV3
		versions []*models.MediaFile
		subtitle *int
		want     int
		start    float64
	}{
		"channel, same length":         {playback.PlayOriginTVV3, []*models.MediaFile{longer, shorter, sameLength}, nil, sameLength.ID, 1803},
		"channel, only another has it": {playback.PlayOriginTVV3, []*models.MediaFile{longer, sameLength}, new(0), longer.ID, 2400},
		"channel, longer":              {playback.PlayOriginTVV3, []*models.MediaFile{shorter, longer}, nil, longer.ID, 2400},
		"channel, shorter":             {playback.PlayOriginTVV3, []*models.MediaFile{shorter}, nil, shorter.ID, 1200},
		"library keeps its order":      {"", []*models.MediaFile{longer, shorter, sameLength}, nil, longer.ID, 1800},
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
			request.SubtitleTrackIndex = tc.subtitle
			request.ClientPlaybackContext.Deliveries[playback.DeliveryClassHLSV3] = playback.DeliveryCapabilityV3{
				Enabled: true, SupportedOnDevice: true, Containers: []string{"hls"},
				VideoCodecs: []string{"h264"}, AudioDecodeCodecs: []string{"aac"},
				Subtitles: playback.DeliverySubtitleCapabilitiesV3{EmbeddedText: true, SidecarText: true},
			}

			response := startPlaybackDecisionV2(t, handler, marshalV3StartRequest(t, request))

			check := func(response playback.DecisionResponseV3, id int, start float64) {
				t.Helper()
				plan := response.PlaybackPlan
				if plan == nil {
					t.Fatalf("nothing played; terminal = %#v", response.Terminal)
				}
				if got := plan.Timeline.SourceStartSeconds; plan.EffectiveMediaFileID != id || got != start {
					t.Fatalf("played version %d at %v, want %d at %v", plan.EffectiveMediaFileID, got, id, start)
				}
			}
			check(response, tc.want, tc.start)
			sessionID := response.SessionID
			replan := func(id string, operation playback.ReplanOperationV3, position float64, failure playback.FailureV3) playback.DecisionResponseV3 {
				plan := response.PlaybackPlan
				response = replanPlaybackDecisionV2(t, handler, sessionID, playback.ReplanRequestV3{
					Operation: operation, PositionSeconds: position, QualityPreference: playback.QualityAutoV3,
					ProtocolVersion: playback.ProtocolV3, PlaybackAttemptID: request.PlaybackAttemptID, ClientFeatures: request.ClientFeatures,
					ReplanRequestID: id, FailedPlanID: plan.PlanID, PlanAttemptID: id + "-attempt",
					PlanAttemptKey: plan.PlanAttemptKey, AttemptCount: 1, SelectedTracks: plan.SelectedTracks,
					Capabilities: request.Capabilities, ClientPlaybackContext: request.ClientPlaybackContext,
					Failure: failure,
				})
				return response
			}
			// Rewound to before the scheduled file's start, it stays there.
			check(replan("channel-quality", playback.ReplanOperationQualityChangeV3, 100, playback.FailureV3{}), tc.want, 100)
			if tc.origin != playback.PlayOriginTVV3 {
				return
			}
			// The version playing leaves the catalog, and the scheduled file plays
			// from the same moment of the slot.
			delete(byID, tc.want)
			handler.FileVersionFetcher = testPlaybackFileVersionFetcher{}
			request.Capabilities.MaxResolution = "2160p"
			request.Capabilities.VideoDecode[0].MaxWidth, request.Capabilities.VideoDecode[0].MaxHeight = 3840, 2160
			request.Capabilities.VideoDecode[0].Levels = []int{41, 51}
			check(replan("channel-gone", playback.ReplanOperationFailureRecoveryV3, tc.start+60, playback.FailureV3{Classification: "network_error"}), scheduled.ID, 1860)
		})
	}
}
