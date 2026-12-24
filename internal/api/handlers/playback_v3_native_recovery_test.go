package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"testing"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/nodeauth/nodeauthtest"
	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/nodepool/nodepooltest"
	"github.com/Silo-Server/silo-server/internal/playback"
)

// TestRemapSubtitleSelectionAcrossSubtitleFormats covers #1034: auto quality
// swaps from an HDR edition with PGS subtitles to an SDR edition with SRT ones.
// The selection keeps its language and forced/SDH variant in the effective
// file's format instead of failing playback.
func TestRemapSubtitleSelectionAcrossSubtitleFormats(t *testing.T) {
	source := &models.MediaFile{ID: 1, SubtitleTracks: []models.SubtitleTrack{
		{Language: "fre", Codec: "hdmv_pgs_subtitle", Forced: true},
		{Language: "fre", Codec: "hdmv_pgs_subtitle"},
	}}
	cases := []struct {
		name   string
		target *models.MediaFile
		from   int
		want   int
	}{
		{"embedded srt", &models.MediaFile{ID: 2, SubtitleTracks: []models.SubtitleTrack{
			{Language: "fre", Codec: "subrip", Forced: true},
			{Language: "fre", Codec: "subrip"},
		}}, 1, 1},
		{"embedded teletext", &models.MediaFile{ID: 2, SubtitleTracks: []models.SubtitleTrack{
			{Language: "fre", Codec: "dvb_teletext"},
		}}, 1, 0},
		{"keeps forced variant", &models.MediaFile{ID: 2, SubtitleTracks: []models.SubtitleTrack{
			{Language: "fre", Codec: "subrip"},
			{Language: "fre", Codec: "subrip", Forced: true},
		}}, 0, 1},
		{"external srt", &models.MediaFile{ID: 2,
			ExternalSubtitles: []models.ExternalSubtitle{{Language: "fre", Format: "srt"}},
			SubtitleTracks:    []models.SubtitleTrack{{Language: "eng", Codec: "subrip"}},
		}, 1, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			request := playback.StartRequestV3{SubtitleTrackIndex: new(tc.from)}
			handler := &PlaybackHandler{}
			if dropped, err := handler.remapSubtitleSelectionV3(t.Context(), source, tc.target, &request); err != nil || dropped {
				t.Fatalf("dropped=%v err=%v", dropped, err)
			}
			if *request.SubtitleTrackIndex != tc.want {
				t.Fatalf("remapped to %d, want %d", *request.SubtitleTrackIndex, tc.want)
			}
			if request.SubtitleTrackID != playback.TrackIDV3(tc.target.ID, "subtitle", tc.want) {
				t.Fatalf("track id = %q", request.SubtitleTrackID)
			}
		})
	}

	request := playback.StartRequestV3{SubtitleTrackIndex: new(1)}
	other := &models.MediaFile{ID: 3, SubtitleTracks: []models.SubtitleTrack{{Language: "eng", Codec: "subrip"}}}
	dropped, err := (&PlaybackHandler{}).remapSubtitleSelectionV3(t.Context(), source, other, &request)
	if err != nil || !dropped || request.SubtitleTrackIndex != nil || request.SubtitleTrackID != "" {
		t.Fatalf("a language the effective file lacks must drop the selection: dropped=%v err=%v request=%+v", dropped, err, request)
	}
}

// A client that switches between native-selectable rows on the stream it
// plays reports the switch, and the server answers with the same media: same
// file, delivery, stream and recipe, with only the subtitle selection moved.
// The client then applies the plan in place.
func TestNativeSubtitleSwitchReplansTheSameMedia(t *testing.T) {
	for name, replan := range map[string]func(*playback.ReplanRequestV3){
		"subtitle_track_changed": func(r *playback.ReplanRequestV3) {
			r.Operation = playback.ReplanOperationFailureRecoveryV3
			r.Failure = playback.FailureV3{Classification: "subtitle_track_changed"}
		},
		"track_change": func(r *playback.ReplanRequestV3) {
			r.Operation = playback.ReplanOperationTrackChangeV3
		},
	} {
		t.Run(name, func(t *testing.T) {
			file := v3HandlerFixtureFile(t)
			file.Container = "mkv"
			file.FilePath = writePlaybackTestMediaFile(t, "movie.mkv")
			file.AudioTracks[0].Language = "eng"
			file.SubtitleTracks = []models.SubtitleTrack{
				{Index: 2, ContainerTrackID: "3", Codec: "subrip", Language: "eng"},
				{Index: 3, ContainerTrackID: "4", Codec: "subrip", Language: "spa"},
			}
			handler := newKeyedPlaybackHandler(playback.NewSessionManager(0, 0), testPlaybackFileResolver{file: file})
			handler.ItemAccess = allowAllPlaybackItemAccess{}
			handler.SettingsRepo = &mutablePlaybackSettingsV3{values: map[string]string{"allow_4k_transcode": "true"}}
			// A proxy URL carries its stream token in the path, so signing it
			// again would look like a new stream.
			handler.JWTSecret = "native-subtitle-switch-test"
			handler.NodeKeys = nodeauthtest.SameKey("native-subtitle-switch-test")
			proxies := nodepool.NewProxyPool()
			proxies.SetNodes([]*nodepool.Node{{ID: 42, Enabled: true, Healthy: true, URL: "http://proxy-1.example"}})
			handler.NodePlanner = nodepool.NewPlanner(proxies, nodepooltest.NewTranscodePool())
			handler.v3RouteNodeProbe = func(context.Context, string) bool { return true }
			start := v3HandlerStartRequest()
			start.Capabilities.Containers = []string{"mkv"}
			start.ClientFeatures = append(start.ClientFeatures, playback.FeatureEmbeddedSubtitlesV3)
			start.SubtitleTrackIndex = new(0)
			start.SubtitleTrackID = playback.TrackIDV3(file.ID, "subtitle", 0)
			caps := start.ClientPlaybackContext.Deliveries[playback.DeliveryClassOriginalHTTPV3]
			caps.Subtitles.NativeEmbedded = []playback.NativeEmbeddedSubtitleCapabilityV3{{
				Container: "mkv", Codecs: []string{"subrip"}, TrackIdentity: "container_track_id",
				Limitations: []string{playback.NativeEmbeddedLimitationForcedUnlistedV3, playback.NativeEmbeddedLimitationHiddenTrackPreemptionV3, playback.NativeEmbeddedLimitationLiteralOverrideTagsV3},
			}}
			start.ClientPlaybackContext.Deliveries[playback.DeliveryClassOriginalHTTPV3] = caps
			// Limitations and the inventory's stream identity are /api/v2 only.
			started, err := handler.startPlaybackV2ForTest(t, start)
			if err != nil || started.PlaybackPlan == nil {
				t.Fatalf("start: %+v, %v", started, err)
			}
			before := started.PlaybackPlan
			if before.Delivery != playback.DeliveryOriginalHTTPV3 || before.Subtitle.Embedded == nil || before.Subtitle.Embedded.ContainerTrackID != "3" ||
				urlOriginV3(before.Stream.URL) != "http://proxy-1.example" {
				t.Fatalf("start plan = %+v subtitle = %+v, want native track 3 through the proxy", before, before.Subtitle)
			}
			for i, row := range before.Subtitle.Inventory {
				if !row.NativeSelectable || row.StreamIndex == nil || *row.StreamIndex != file.SubtitleTracks[i].Index || row.ContainerTrackID != file.SubtitleTracks[i].ContainerTrackID || row.URL == "" {
					t.Fatalf("inventory row %d = %+v, want a native-selectable row with its stream identity and fallback URL", i, row)
				}
			}

			spanish := 1
			request := playback.ReplanRequestV3{
				ProtocolVersion: playback.ProtocolV3, PlaybackAttemptID: start.PlaybackAttemptID,
				ReplanRequestID: "native-switch-0001", FailedPlanID: before.PlanID, PlanAttemptID: "native-switch-attempt-0001",
				PlanAttemptKey: before.PlanAttemptKey, AttemptedPlanKeys: []string{before.PlanAttemptKey}, AttemptCount: 1, PositionSeconds: 300,
				SelectedTracks: playback.SelectedTracksV3{Audio: before.SelectedTracks.Audio, Subtitle: &playback.TrackIdentityV3{ID: playback.TrackIDV3(file.ID, "subtitle", spanish), Index: &spanish}},
				Capabilities:   start.Capabilities, ClientPlaybackContext: start.ClientPlaybackContext,
			}
			replan(&request)
			body, err := json.Marshal(request)
			if err != nil {
				t.Fatal(err)
			}
			rr := replanPlaybackRecorderV2(t, handler, started.SessionID, body)
			var switched playback.DecisionResponseV3
			if rr.Code != http.StatusOK || json.Unmarshal(rr.Body.Bytes(), &switched) != nil || switched.PlaybackPlan == nil {
				t.Fatalf("switch status = %d, body = %s", rr.Code, rr.Body.String())
			}
			after := switched.PlaybackPlan
			if after.EffectiveMediaFileID != before.EffectiveMediaFileID || after.Delivery != before.Delivery || after.Stream.URL != before.Stream.URL || !reflect.DeepEqual(after.EffectiveRecipe, before.EffectiveRecipe) || !reflect.DeepEqual(after.SelectedTracks.Audio, before.SelectedTracks.Audio) {
				t.Fatalf("switch changed the media:\nbefore %+v\nafter  %+v", before, after)
			}
			if after.Subtitle.Embedded == nil || after.Subtitle.Embedded.StreamIndex != 3 || after.Subtitle.Embedded.ContainerTrackID != "4" || after.Subtitle.TrackID != playback.TrackIDV3(file.ID, "subtitle", spanish) {
				t.Fatalf("subtitle = %+v, want native track 4", after.Subtitle)
			}
		})
	}
}
