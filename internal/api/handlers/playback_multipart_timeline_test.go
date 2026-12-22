package handlers

import (
	"context"
	"errors"
	"fmt"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// splitEpisodeParts is a two-part split episode whose first part also has a
// second version: its files share the series' content ID, so only the episode
// finds them.
func splitEpisodeParts() map[int]*models.MediaFile {
	part := func(id, index, duration int, container string) *models.MediaFile {
		return &models.MediaFile{
			ID: id, ContentID: "series-1", EpisodeID: "episode-1", MediaFolderID: 7,
			FilePath: fmt.Sprintf("/tv/Show/Season 01/Show - S01E01 - part%d.%s", index, container),
			Duration: duration, PresentationKind: "split_episode", PresentationGroupKey: "show - s01e01",
			PresentationPartIndex: index, PresentationPartTotal: 2,
		}
	}
	return map[int]*models.MediaFile{
		41: part(41, 1, 120, "mkv"),
		50: part(50, 1, 120, "mp4"),
		42: part(42, 2, 120, "mkv"),
	}
}

func newMultipartPersistHandler(t *testing.T, files map[int]*models.MediaFile) (*PlaybackHandler, func(position float64, fileID int) (pos, dur float64, completed bool)) {
	t.Helper()
	store := newPlaybackTestStore(t)
	handler := newKeyedPlaybackHandler(playback.NewSessionManager(0, 0), mapPlaybackFileResolver{files: files})
	handler.StoreProvider = testUserStoreProvider{store: store}
	var episode []*models.MediaFile
	for _, file := range files {
		episode = append(episode, file)
	}
	handler.FileVersionFetcher = testPlaybackFileVersionFetcher{byEpisode: map[string][]*models.MediaFile{"episode-1": episode}}
	stop := func(position float64, fileID int) (float64, float64, bool) {
		t.Helper()
		handler.persistStopAndHistory(handler.withNativeStop(t.Context(), nil, "session-1", playback.StopReceiptV3{StopID: uuid.NewString()}), &playback.Session{
			ID: "session-" + t.Name(), UserID: 1, ProfileID: "profile-1", MediaFileID: fileID, Position: position,
		})
		progress, err := store.GetProgress(context.Background(), "profile-1", "episode-1")
		if err != nil {
			t.Fatalf("get progress: %v", err)
		}
		if progress == nil {
			return -1, -1, false
		}
		return progress.PositionSeconds, progress.DurationSeconds, progress.Completed
	}
	return handler, stop
}

// A part's stop is saved on its episode's whole timeline: the earlier part's
// duration plus the position inside this part, and only the last part can
// finish the episode.
func TestPersistStopAndHistoryMultipartItemTimeline(t *testing.T) {
	t.Run("second part saves the whole-item position", func(t *testing.T) {
		_, stop := newMultipartPersistHandler(t, splitEpisodeParts())
		if pos, dur, completed := stop(35, 42); pos != 155 || dur != 240 || completed {
			t.Fatalf("progress = %v/%v completed=%v, want 155/240 in progress", pos, dur, completed)
		}
	})
	t.Run("finishing the first part leaves the episode unwatched", func(t *testing.T) {
		_, stop := newMultipartPersistHandler(t, splitEpisodeParts())
		if pos, dur, completed := stop(119, 41); pos != 119 || dur != 240 || completed {
			t.Fatalf("progress = %v/%v completed=%v, want 119/240 in progress", pos, dur, completed)
		}
	})
	t.Run("finishing the last part watches the episode", func(t *testing.T) {
		_, stop := newMultipartPersistHandler(t, splitEpisodeParts())
		if _, _, completed := stop(115, 42); !completed {
			t.Fatal("episode not watched after its last part finished")
		}
	})
	t.Run("a resume the server moved to the second part saves that part's position", func(t *testing.T) {
		handler, _ := newMultipartPersistHandler(t, splitEpisodeParts())
		handler.persistStopAndHistory(handler.withNativeStop(t.Context(), nil, "session-moved", playback.StopReceiptV3{StopID: uuid.NewString()}), &playback.Session{
			ID: "session-moved", UserID: 1, ProfileID: "profile-1", RequestedMediaFileID: 41, MediaFileID: 42, Position: 35,
		})
		store, _ := handler.StoreProvider.ForUser(context.Background(), 1)
		progress, err := store.GetProgress(context.Background(), "profile-1", "episode-1")
		if err != nil || progress == nil || progress.PositionSeconds != 155 {
			t.Fatalf("progress = %+v (err %v), want 155 on the whole episode", progress, err)
		}
	})
	t.Run("playing file removed before stop", func(t *testing.T) {
		files := splitEpisodeParts()
		files[42].MissingSince = new(time.Now())
		// A shorter remaining copy must not turn this stop into completion.
		shorter := *files[42]
		shorter.ID, shorter.Duration, shorter.MissingSince = 43, 60, nil
		files[43] = &shorter
		_, stop := newMultipartPersistHandler(t, files)
		if pos, _, _ := stop(65, 42); pos != -1 {
			t.Fatalf("position %v for a missing final part", pos)
		}
	})
	t.Run("playing file removed before stop with an equal copy left", func(t *testing.T) {
		files := splitEpisodeParts()
		files[42].MissingSince = new(time.Now())
		// The remaining copy spans the whole part, so the timeline is unchanged.
		same := *files[42]
		same.ID, same.MissingSince = 43, nil
		files[43] = &same
		_, stop := newMultipartPersistHandler(t, files)
		if pos, dur, completed := stop(65, 42); pos != 185 || dur != 240 || completed {
			t.Fatalf("progress = %v/%v completed=%v, want 185/240 in progress", pos, dur, completed)
		}
	})
	t.Run("shorter final version ends the presentation", func(t *testing.T) {
		files := splitEpisodeParts()
		shorter := *files[42]
		shorter.ID, shorter.Duration = 43, 60
		files[43] = &shorter
		_, stop := newMultipartPersistHandler(t, files)
		if _, _, completed := stop(60, 43); !completed {
			t.Fatal("reached the end of the last file without finishing the episode")
		}
	})
	t.Run("a missing part saves nothing", func(t *testing.T) {
		files := splitEpisodeParts()
		delete(files, 41)
		delete(files, 50)
		_, stop := newMultipartPersistHandler(t, files)
		if pos, _, _ := stop(35, 42); pos != -1 {
			t.Fatalf("progress position = %v, want no row for an unplaceable part", pos)
		}
	})
}

// resumeAt resolves a saved whole-item position for a client with the feature.
func resumeAt(t *testing.T, h *PlaybackHandler, requested *models.MediaFile, position float64) startResumeV3 {
	t.Helper()
	r := httptest.NewRequest("POST", "/", nil).WithContext(newAuthorizedPlaybackContext())
	req := playback.StartRequestV3{ClientFeatures: []string{playback.FeatureMultipartItemTimelineV3}}
	start, err := h.applyStartResumeV3(r, req, requested, 0, &userstore.WatchProgress{PositionSeconds: position, DurationSeconds: 240})
	if err != nil {
		t.Fatal(err)
	}
	return start
}

type failingPlaybackFileVersionFetcher struct{}

func (failingPlaybackFileVersionFetcher) GetByContentID(context.Context, string) ([]*models.MediaFile, error) {
	return nil, errors.New("database unavailable")
}

func (failingPlaybackFileVersionFetcher) GetByEpisodeID(context.Context, string) ([]*models.MediaFile, error) {
	return nil, errors.New("database unavailable")
}

// A stop that can be retried reports a failed read of the part's timeline
// instead of finishing without its history.
func TestPersistStopAndHistoryMultipartLookupFailureIsRetried(t *testing.T) {
	handler, _ := newMultipartPersistHandler(t, splitEpisodeParts())
	handler.FileVersionFetcher = failingPlaybackFileVersionFetcher{}
	result := handler.persistStopAndHistory(handler.withNativeStop(context.Background(), nil, "session-1", playback.StopReceiptV3{StopID: "stop-1"}), &playback.Session{
		ID: "session-1", UserID: 1, ProfileID: "profile-1", MediaFileID: 42, Position: 35,
	})
	if result.WatchStateErr == nil {
		t.Fatalf("result = %+v, want a retryable error", result)
	}
}

func TestMultipartResumeAndReplan(t *testing.T) {
	for _, rewatch := range []bool{false, true} {
		t.Run(fmt.Sprintf("rewatch=%t", rewatch), func(t *testing.T) {
			f := newVersionChangeFixtureV3(t, func(f *versionChangeFixtureV3) {
				for i, file := range []*models.MediaFile{f.source, f.alternate} {
					file.PresentationKind, file.PresentationGroupKey = "multipart_movie", "movie"
					file.PresentationPartIndex, file.PresentationPartTotal, file.Duration = i+1, 2, 120
				}
				f.startRequest.ClientFeatures = append(f.startRequest.ClientFeatures, playback.FeatureMultipartItemTimelineV3)
				f.startRequest.SubtitleTrackID, f.startRequest.SubtitleTrackIndex = "", nil
				seed := func(pos float64) {
					if err := f.store.SetProgress(t.Context(), "profile-1", f.source.ContentID, pos, 240, userstore.ProgressThresholds{}); err != nil {
						t.Fatal(err)
					}
				}
				if rewatch {
					seed(235)
				}
				seed(155)
			})
			f.handler.waitForPlaybackStartSideEffectsV3(t.Context(), f.started.SessionID)
			plan := f.started.PlaybackPlan
			if plan.EffectiveMediaFileID != f.alternate.ID || plan.Timeline.SourceStartSeconds != 35 {
				t.Fatalf("resumed file %d at %v, want part 2 at 35", plan.EffectiveMediaFileID, plan.Timeline.SourceStartSeconds)
			}
			if rewatch {
				// A failed read of the resumed file must not turn the original
				// part into a fallback at the resumed part's local time.
				record, err := f.handler.PlanStoreV3.GetAttempt(t.Context(), f.started.SessionID)
				if err != nil {
					t.Fatal(err)
				}
				f.handler.fileResolver = mapPlaybackFileResolver{files: map[int]*models.MediaFile{f.source.ID: f.source}}
				r := httptest.NewRequest("POST", "/", nil).WithContext(newAuthorizedPlaybackContext())
				nextContext := f.startRequest.ClientPlaybackContext
				nextContext.Output.OutputContextID = "route-2"
				_, _, _, failure := f.handler.executeReplanV3(r, record, playback.ReplanRequestV3{
					Operation: playback.ReplanOperationOutputChangeV3, PositionSeconds: 35,
					ProtocolVersion: playback.ProtocolV3, PlaybackAttemptID: f.startRequest.PlaybackAttemptID, ClientFeatures: f.startRequest.ClientFeatures,
					ReplanRequestID: "multipart-output", FailedPlanID: plan.PlanID, PlanAttemptID: "multipart-output-attempt",
					PlanAttemptKey: plan.PlanAttemptKey, AttemptCount: 1, SelectedTracks: plan.SelectedTracks,
					Capabilities: f.startRequest.Capabilities, ClientPlaybackContext: nextContext,
				})
				if failure == nil || failure.reason != "source_unavailable" {
					t.Fatalf("replan without playing file = %v, want source_unavailable", failure)
				}
				return
			}
			next := f.replan(t, f.started, "multipart-quality", playback.ReplanOperationQualityChangeV3, "original", plan.SelectedTracks)
			if got := next.PlaybackPlan.EffectiveMediaFileID; got != f.alternate.ID {
				t.Fatalf("quality change switched from part 2 to file %d", got)
			}
		})
	}
}

func TestMultipartResumeSubtitleOnPlayingPart(t *testing.T) {
	for _, idOnly := range []bool{true, false} {
		t.Run(fmt.Sprintf("idOnly=%t", idOnly), func(t *testing.T) {
			f := newVersionChangeFixtureV3(t, func(f *versionChangeFixtureV3) {
				for i, file := range []*models.MediaFile{f.source, f.alternate} {
					file.PresentationKind, file.PresentationGroupKey = "multipart_movie", "movie"
					file.PresentationPartIndex, file.PresentationPartTotal, file.Duration = i+1, 2, 120
				}
				f.startRequest.ClientFeatures = append(f.startRequest.ClientFeatures, playback.FeatureMultipartItemTimelineV3)
				if idOnly {
					f.startRequest.SubtitleTrackIndex = nil
				} else {
					f.startRequest.SubtitleTrackID = ""
				}
				f.alternate.ExternalSubtitles = []models.ExternalSubtitle{
					{Path: writePlaybackTestMediaFile(t, "part2.ja.ass"), Language: "jpn", Format: "ass"},
					{Path: writePlaybackTestMediaFile(t, "part2.en.ass"), Language: "eng", Format: "ass"},
				}
				if err := f.store.SetProgress(t.Context(), "profile-1", f.source.ContentID, 155, 240, userstore.ProgressThresholds{}); err != nil {
					t.Fatal(err)
				}
			})
			f.handler.waitForPlaybackStartSideEffectsV3(t.Context(), f.started.SessionID)
			if got := selectedTrackIDV3(f.started.PlaybackPlan.SelectedTracks.Subtitle); got != playback.TrackIDV3(f.alternate.ID, "subtitle", 1) {
				t.Fatalf("resumed with %q, want part 2 English track", got)
			}
		})
	}
}

func TestMultipartResumeChoosesVersionContainingPosition(t *testing.T) {
	files := splitEpisodeParts()
	for _, file := range files {
		file.FilePath = writePlaybackTestMediaFile(t, fmt.Sprintf("%d.mkv", file.ID))
	}
	short := *files[42]
	short.ID, short.Duration = 40, 60
	files[40] = &short
	handler, _ := newMultipartPersistHandler(t, files)
	for _, id := range []int{41, 40} {
		if start := resumeAt(t, handler, files[id], 210); start.file.ID != 42 || *start.position != 90 {
			t.Fatalf("resume opened file %d at %v, want 90 on the longer second part", start.file.ID, *start.position)
		}
	}
}

// lowerVersionV3 reads catalog rows without probing them, so a stored zero
// duration is unknown rather than shorter than the resume point.
func TestMultipartLowerVersionKeepsCopyOfUnknownLength(t *testing.T) {
	part := func(id int, resolution string, duration int) *models.MediaFile {
		return &models.MediaFile{
			ID: id, ContentID: "movie-1", MediaFolderID: 7, Resolution: resolution, Duration: duration,
			PresentationKind: "multipart_movie", PresentationGroupKey: "movie", PresentationPartIndex: 2, PresentationPartTotal: 2,
		}
	}
	base, lower := part(1, "2160p", 120), part(2, "1080p", 0)
	h := &PlaybackHandler{FileVersionFetcher: testPlaybackFileVersionFetcher{byContent: map[string][]*models.MediaFile{"movie-1": {base, lower}}}}
	settings := playback.PlannerSettingsV3{TranscodeEnabled: true}
	req := playback.StartRequestV3{StartPosition: new(35.0)}
	if h.lowerVersionV3(t.Context(), req, base, settings, catalog.AccessFilter{}) == nil {
		t.Fatal("dropped the lower copy whose length is unknown")
	}
	lower.Duration = 30
	if h.lowerVersionV3(t.Context(), req, base, settings, catalog.AccessFilter{}) != nil {
		t.Fatal("offered a lower copy that ends before the resume point")
	}
}

// A resume that moves to a later part carries the original audio choice.
// For a viewer who cannot convert audio, the part that plays still refines
// the server's choice to a track it plays as it is, on its first copy and on
// any fallback copy, as a switch to another version does.
func TestMultipartResumeRefinesAudioWithoutConversion(t *testing.T) {
	ac3 := models.AudioTrack{Language: "en", Codec: "ac3", Channels: 2, Layout: "stereo", Default: true}
	aac := models.AudioTrack{Language: "en", Codec: "aac", Channels: 2, Layout: "stereo"}
	part := func(id, index int, tracks ...models.AudioTrack) *models.MediaFile {
		file := v3HandlerFixtureFile(t)
		file.ID, file.Duration, file.CodecAudio, file.AudioTracks = id, 120, "ac3", tracks
		file.PresentationKind, file.PresentationGroupKey = "multipart_movie", "movie"
		file.PresentationPartIndex, file.PresentationPartTotal = index, 2
		return file
	}
	for _, tc := range []struct {
		name   string
		second []*models.MediaFile // the copies of part two
		want   int
	}{
		{name: "first copy", second: []*models.MediaFile{part(91, 2, ac3, aac)}, want: 91},
		{name: "fallback copy", second: []*models.MediaFile{part(91, 2, ac3), part(92, 2, ac3, aac)}, want: 92},
	} {
		t.Run(tc.name, func(t *testing.T) {
			first := part(90, 1, ac3)
			if len(tc.second) > 1 {
				tc.second[1].Bitrate = 4_000
			}
			limits := playback.SessionLimits{TranscodingDisabled: true, AudioTranscodingDisabled: true}
			handler := audioLimitsHandlerV3(limits, first, append([]*models.MediaFile{first}, tc.second...)...)
			stubCopySeekAnchorV3(handler)
			store := newPlaybackTestStore(t)
			handler.StoreProvider = testUserStoreProvider{store: store}
			if err := store.SetProgress(t.Context(), "profile-1", first.ContentID, 155, 240, userstore.ProgressThresholds{}); err != nil {
				t.Fatal(err)
			}
			request := v3HandlerStartRequest()
			request.FileID = first.ID
			request.ClientFeatures = append(request.ClientFeatures, playback.FeatureMultipartItemTimelineV3)
			request.ClientPlaybackContext.Deliveries[playback.DeliveryClassProgressiveV3] = playback.DeliveryCapabilityV3{Enabled: true, SupportedOnDevice: true, Subtitles: playback.DeliverySubtitleCapabilitiesV3{SidecarText: true}}
			played, err := handler.StartPlaybackV2(newAuthorizedPlaybackContext(), PlaybackCaller{UserID: 1, ProfileID: "profile-1", InstallationID: serviceInstallation}, request)
			if err != nil {
				t.Fatal(err)
			}
			plan := played.PlaybackPlan
			if plan == nil || plan.EffectiveMediaFileID != tc.want || plan.SelectedTracks.Audio == nil || plan.SelectedTracks.Audio.Index == nil || *plan.SelectedTracks.Audio.Index != 1 {
				t.Fatalf("start = plan %+v terminal %+v; want AAC on file %d", plan, played.Terminal, tc.want)
			}
		})
	}
}

func TestMultipartResumeLookupFailure(t *testing.T) {
	files := splitEpisodeParts()
	h, _ := newMultipartPersistHandler(t, files)
	h.FileVersionFetcher = failingPlaybackFileVersionFetcher{}
	r := httptest.NewRequest("POST", "/", nil).WithContext(newAuthorizedPlaybackContext())
	req := v3HandlerStartRequest()
	req.ClientFeatures = append(req.ClientFeatures, playback.FeatureMultipartItemTimelineV3)
	_, err := h.applyStartResumeV3(r, req, files[41], 0, &userstore.WatchProgress{PositionSeconds: 155, DurationSeconds: 240})
	assertPlaybackOperationError(t, err, 503, "unavailable")
}

func TestMultipartResumeFallback(t *testing.T) {
	for _, scenario := range []string{"subtitle", "short", "audio only", "quality menu", "short menu"} {
		t.Run(scenario, func(t *testing.T) {
			f := newVersionChangeFixtureV3(t, func(f *versionChangeFixtureV3) {
				for i, file := range []*models.MediaFile{f.source, f.alternate} {
					file.PresentationKind, file.PresentationGroupKey = "multipart_movie", "movie"
					file.PresentationPartIndex, file.PresentationPartTotal, file.Duration = i+1, 2, 120
				}
				f.startRequest.ClientFeatures = append(f.startRequest.ClientFeatures, playback.FeatureMultipartItemTimelineV3)
				high := *f.source
				high.ID, high.PresentationPartIndex = 70, 2
				high.ExternalSubtitles = nil
				if scenario == "quality menu" || scenario == "short menu" {
					f.startRequest.QualityPreference = "original"
				} else {
					f.startRequest.BandwidthEstimateKbps = new(12000)
				}
				if scenario == "subtitle" {
					f.alternate.ExternalSubtitles = append([]models.ExternalSubtitle(nil), f.source.ExternalSubtitles...)
				} else {
					f.startRequest.SubtitleTrackID, f.startRequest.SubtitleTrackIndex = "", nil
				}
				switch scenario {
				case "audio only":
					high.AudioTracks = high.AudioTracks[:1]
				case "short", "short menu":
					// Only the larger copy stretches as far as this resume point.
					f.alternate.Duration = 30
				}
				f.handler.FileVersionFetcher = testPlaybackFileVersionFetcher{byContent: map[string][]*models.MediaFile{f.source.ContentID: {f.source, &high, f.alternate}}}
				f.handler.fileResolver = mapPlaybackFileResolver{files: map[int]*models.MediaFile{f.source.ID: f.source, high.ID: &high, f.alternate.ID: f.alternate}}
				if err := f.store.SetProgress(t.Context(), "profile-1", f.source.ContentID, 155, 240, userstore.ProgressThresholds{}); err != nil {
					t.Fatal(err)
				}
			})
			f.handler.waitForPlaybackStartSideEffectsV3(t.Context(), f.started.SessionID)
			plan := f.started.PlaybackPlan
			switch scenario {
			case "audio only":
				if plan.EffectiveMediaFileID != f.alternate.ID || selectedTrackIDV3(plan.SelectedTracks.Audio) != playback.TrackIDV3(f.alternate.ID, "audio", 0) {
					t.Fatalf("fallback selected %s, want Japanese on the lower bitrate copy", selectedTrackIDV3(plan.SelectedTracks.Audio))
				}
			case "quality menu":
				next := f.replan(t, f.started, "multipart-menu", playback.ReplanOperationQualityChangeV3, "original", plan.SelectedTracks)
				if len(next.PlaybackPlan.AvailableQualities) < 2 {
					t.Fatal("lost the lower copy of the playing part on replan")
				}
			case "short menu":
				if len(plan.AvailableQualities) > 1 {
					t.Fatal("offered qualities from a copy too short for this resume point")
				}
			case "short":
				if plan.EffectiveMediaFileID == f.alternate.ID {
					t.Fatalf("seek to %v on a 30 second copy", plan.Timeline.SourceStartSeconds)
				}
			default:
				if plan.EffectiveMediaFileID != f.alternate.ID || plan.SelectedTracks.Subtitle == nil {
					t.Fatalf("fallback picked %d with subtitle %v", plan.EffectiveMediaFileID, plan.SelectedTracks.Subtitle)
				}
			}
		})
	}
}

type transientPlayedFileResolver struct {
	file   *models.MediaFile
	failed bool
}

func (r *transientPlayedFileResolver) GetByID(context.Context, int) (*models.MediaFile, error) {
	if !r.failed {
		r.failed = true
		return nil, errors.New("lookup interrupted")
	}
	return r.file, nil
}

func TestDetachedProgressRetriesPlayedFile(t *testing.T) {
	f := newPlaybackServiceFixture(t)
	if err := f.manager.StopSession(f.session.ID); err != nil {
		t.Fatal(err)
	}
	store := newPlaybackTestStore(t)
	f.handler.StoreProvider = testUserStoreProvider{store: store}
	f.handler.fileResolver = &transientPlayedFileResolver{file: &models.MediaFile{ID: 100, ContentID: "movie-1", Duration: 120}}
	if _, err := f.handler.ApplyProgressV2(f.ctx, f.caller, f.session.ID, PlaybackProgressCommand{Sequence: 1, Position: 35}); err != nil {
		t.Fatal(err)
	}
	saved, err := store.GetProgress(t.Context(), "profile-1", "movie-1")
	if err != nil || saved == nil || saved.PositionSeconds != 35 {
		t.Fatalf("saved progress = %v (%v), want 35", saved, err)
	}
}

func TestMultipartReplanPastRequestedCopy(t *testing.T) {
	f := newVersionChangeFixtureV3(t, func(f *versionChangeFixtureV3) {
		for _, file := range []*models.MediaFile{f.source, f.alternate} {
			file.PresentationKind, file.PresentationGroupKey = "multipart_movie", "movie"
			file.PresentationPartIndex, file.PresentationPartTotal = 2, 2
		}
		f.source.Duration, f.alternate.Duration = 60, 120
		f.startRequest.SubtitleTrackID, f.startRequest.SubtitleTrackIndex = "", nil
		f.startRequest.StartPosition = new(0.0)
		f.startRequest.BandwidthEstimateKbps = new(12000)
	})
	f.handler.waitForPlaybackStartSideEffectsV3(t.Context(), f.started.SessionID)
	plan := f.started.PlaybackPlan
	if plan.EffectiveMediaFileID != f.alternate.ID {
		t.Fatalf("expected the lower bitrate version, got %d", plan.EffectiveMediaFileID)
	}
	record, err := f.handler.PlanStoreV3.GetAttempt(t.Context(), f.started.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("POST", "/", nil).WithContext(newAuthorizedPlaybackContext())
	next, _, _, failure := f.handler.executeReplanV3(r, record, playback.ReplanRequestV3{
		Operation: playback.ReplanOperationQualityChangeV3, PositionSeconds: 90, QualityPreference: "original",
		ProtocolVersion: playback.ProtocolV3, PlaybackAttemptID: f.startRequest.PlaybackAttemptID, ClientFeatures: f.startRequest.ClientFeatures,
		ReplanRequestID: "multipart-quality", FailedPlanID: plan.PlanID, PlanAttemptID: "multipart-quality-attempt",
		PlanAttemptKey: plan.PlanAttemptKey, AttemptCount: 1, SelectedTracks: plan.SelectedTracks,
		Capabilities: f.startRequest.Capabilities, ClientPlaybackContext: f.startRequest.ClientPlaybackContext,
	})
	if failure != nil || next.PlaybackPlan == nil {
		t.Fatalf("replan failed: %v", failure)
	}
	if id := next.PlaybackPlan.EffectiveMediaFileID; id != f.alternate.ID {
		t.Fatalf("replan returned file %d at %v beyond its end", id, next.PlaybackPlan.Timeline.SourceStartSeconds)
	}
}
