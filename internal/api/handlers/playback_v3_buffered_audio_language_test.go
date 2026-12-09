package handlers

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
)

// A lower buffered version saves bandwidth, but never by swapping the
// language the viewer hears: an English dub source next to a smaller
// Japanese-only release keeps the dub and is transcoded down instead.
func TestLowerBufferedVersionKeepsAudioLanguage(t *testing.T) {
	settings := playback.PlannerSettingsV3{TranscodeEnabled: true, Allow4KTranscode: true}
	cases := []struct {
		name            string
		sourceLanguage  string
		siblingLanguage string
		desired         bool
		wantSibling     bool
	}{
		{name: "other language is declined", sourceLanguage: "en", siblingLanguage: "ja"},
		{name: "other language is declined for a replan's desired track", sourceLanguage: "en", siblingLanguage: "ja", desired: true},
		{name: "same language in another spelling is taken", sourceLanguage: "en", siblingLanguage: "eng", wantSibling: true},
		{name: "same language is taken for a replan's desired track", sourceLanguage: "en", siblingLanguage: "en-US", desired: true, wantSibling: true},
		{name: "untagged sibling is taken", sourceLanguage: "en", siblingLanguage: "", wantSibling: true},
		{name: "untagged source is taken", sourceLanguage: "und", siblingLanguage: "ja", wantSibling: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			handler, source, alternate, startRequest := cellularMultiVersionFixtureV3(t)
			source.AudioTracks = []models.AudioTrack{{Codec: "aac", Channels: 2, Layout: "stereo", Default: true, Language: tc.sourceLanguage}}
			alternate.AudioTracks = []models.AudioTrack{{Codec: "aac", Channels: 2, Layout: "stereo", Default: true, Language: tc.siblingLanguage}}
			startRequest.QualityPreference = playback.QualityAutoV3
			startRequest.BandwidthCapKbps = new(10_000)

			var desired *playback.DesiredTracksV3
			if tc.desired {
				desired = &playback.DesiredTracksV3{Audio: &playback.DesiredAudioTrackV3{FileID: source.ID, Index: 0, Track: source.AudioTracks[0]}}
			}
			req := httptest.NewRequest(http.MethodPost, "/", nil).WithContext(newAuthorizedPlaybackContext())
			chosen, _, _ := handler.lowerBufferedVersionForIntent(req, startRequest, source, source, 0, settings, desired)

			want := source.ID
			if tc.wantSibling {
				want = alternate.ID
			}
			if chosen.ID != want {
				t.Fatalf("chose file %d, want %d (source %d, sibling %d)", chosen.ID, want, source.ID, alternate.ID)
			}
		})
	}
}

func TestStartPlaybackV2AutoUnderCapTranscodesRatherThanSwitchLanguage(t *testing.T) {
	handler, source, alternate, startRequest := cellularMultiVersionFixtureV3(t)
	// A source the server can transcode down, so the start has a choice
	// between that and the smaller sibling (an HDR source this fixture cannot
	// tone map would be refused, and a refusal takes another path).
	source.CodecVideo, source.Resolution, source.Bitrate = "h264", "1080p", 20_000
	source.VideoTracks = []models.VideoTrack{{
		Codec: "h264", Profile: "high", Level: 41, Width: 1920, Height: 1080,
		FrameRate: "24000/1001", Bitrate: 20_000, BitDepth: 8, VideoRange: "SDR", VideoRangeType: "SDR",
	}}
	source.SubtitleTracks = nil
	source.AudioTracks = []models.AudioTrack{{Codec: "aac", Channels: 2, Layout: "stereo", Default: true, Language: "en"}}
	alternate.AudioTracks = []models.AudioTrack{{Codec: "aac", Channels: 2, Layout: "stereo", Default: true, Language: "ja"}}
	startRequest.QualityPreference = playback.QualityAutoV3
	startRequest.BandwidthCapKbps = new(10_000)

	started, err := handler.startPlaybackV2ForTest(t, startRequest)
	if err != nil || started.PlaybackPlan == nil {
		t.Fatalf("start under Auto / 10 Mbps: err=%v response=%#v", err, started)
	}
	t.Cleanup(func() { handler.tm.CloseTranscodeSession(started.SessionID, "") })

	if started.PlaybackPlan.EffectiveMediaFileID != source.ID || started.PlaybackPlan.Delivery != playback.DeliveryTranscodeHLSV3 {
		t.Fatalf("played file %d via %s, want the English source %d transcoded down, not the Japanese sibling %d",
			started.PlaybackPlan.EffectiveMediaFileID, started.PlaybackPlan.Delivery, source.ID, alternate.ID)
	}
}
