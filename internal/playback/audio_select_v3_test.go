package playback

import (
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/models"
)

// The start's audio refinement asks the planner, so a track counts as
// unconverted only when its real route copies it.
func TestPreferUnconvertedAudioTrackV3FollowsThePlanner(t *testing.T) {
	tracks := []models.AudioTrack{
		{Language: "en", Codec: "truehd", Channels: 8, Layout: "7.1", Default: true},
		{Language: "en", Codec: "eac3", Channels: 6, Layout: "5.1(side)"},
	}
	stereoAACV3 := func(r StartRequestV3) StartRequestV3 {
		for class, delivery := range r.ClientPlaybackContext.Deliveries {
			delivery.MaxChannelsByCodec = map[string]int{"aac": 2}
			r.ClientPlaybackContext.Deliveries[class] = delivery
		}
		return r
	}
	for _, test := range []struct {
		name    string
		tracks  []models.AudioTrack
		request func(StartRequestV3) StartRequestV3
		want    int
	}{
		{name: "E-AC-3 copied over a TrueHD conversion", request: func(r StartRequestV3) StartRequestV3 { return r }, want: 1},
		{
			// The original's container is unsupported and HLS decodes only
			// AAC, so E-AC-3 would be downmixed to stereo AAC there while
			// TrueHD keeps 5.1 AAC.
			name: "no swap when the other track is converted too",
			request: func(r StartRequestV3) StartRequestV3 {
				r.Capabilities.Containers = []string{"mp4", "m3u8", "hls"}
				original := r.ClientPlaybackContext.Deliveries[DeliveryClassOriginalHTTPV3]
				original.Containers = []string{"mp4"}
				r.ClientPlaybackContext.Deliveries[DeliveryClassOriginalHTTPV3] = original
				hls := r.ClientPlaybackContext.Deliveries[DeliveryClassHLSV3]
				hls.AudioDecodeCodecs = []string{"aac"}
				r.ClientPlaybackContext.Deliveries[DeliveryClassHLSV3] = hls
				return r
			},
			want: 0,
		},
		{
			// A device that decodes AAC only in stereo: multichannel AAC is
			// converted like TrueHD, while stereo AAC is copied and keeps
			// every channel the conversion would.
			name:    "a codec ceiling counts as a conversion",
			tracks:  []models.AudioTrack{tracks[0], {Language: "en", Codec: "aac", Channels: 6, Layout: "5.1"}},
			request: stereoAACV3,
			want:    0,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			fileTracks := tracks
			if test.tracks != nil {
				fileTracks = test.tracks
			}
			file, request := androidMedia3FFmpegFixtureV3("tv", fileTracks, []string{"aac", "ac3", "eac3"}, 0)
			request = test.request(request)
			outcome := func(index int) StartAudioOutcomeV3 {
				return StartAudioOutcomeFromResultV3(PlanPlaybackV3(PlannerInputV3{
					Request: request, RequestedFile: file, EffectiveFile: file, AudioTrackIndex: index,
					Settings: PlannerSettingsV3{TranscodeEnabled: true}, Registry: testTransformationRegistryV3(),
				}))
			}
			if got := PreferUnconvertedAudioTrackV3(file, 0, outcome); got != test.want {
				t.Fatalf("PreferUnconvertedAudioTrackV3 = %d, want %d (outcomes %+v, %+v)", got, test.want, outcome(0), outcome(1))
			}
		})
	}
}

// Browsers do not agree on which track of a file whose default is not the first
// they play, so its original must not reach a web player that cannot select one.
func TestPlanPlaybackV3WebOriginalNeedsDefaultAudioTrackFirst(t *testing.T) {
	video := detailedFixtureFileV3()
	video.VideoTracks[0].VideoRange, video.VideoTracks[0].VideoRangeType = "SDR", "SDR"
	selects := []string{ClaimClientSelectedAudioTrackV3}
	mp4Default := []string{ClaimNativeMP4DefaultAudioV3}
	mp4 := *video
	mp4.Container = "mp4"
	for name, tc := range map[string]struct {
		file     *models.MediaFile
		platform string
		selected int
		claims   []string
		want     DeliveryV3
	}{
		"web, default":                 {video, "web", 1, nil, DeliveryRemuxProgressiveV3},
		"web, first track":             {video, "web", 0, nil, DeliveryRemuxProgressiveV3},
		"web, default, selects tracks": {video, "web", 1, selects, DeliveryOriginalHTTPV3},
		"web, MP4 default claim":       {&mp4, "web", 1, mp4Default, DeliveryOriginalHTTPV3},
		"web, MP4 default claim, MKV":  {video, "web", 1, mp4Default, DeliveryRemuxProgressiveV3},
		"web audio-only, default":      {audioOnlyFixtureFileV3(), "web", 1, nil, DeliveryRemuxProgressiveV3},
		"android, default":             {video, "android", 1, nil, DeliveryOriginalHTTPV3},
	} {
		t.Run(name, func(t *testing.T) {
			file := *tc.file
			track := file.AudioTracks[0]
			file.AudioTracks = []models.AudioTrack{track, track}
			file.AudioTracks[1].Default = true
			req := validStartRequestV3()
			req.FileID = file.ID
			req.Capabilities.VideoDecode = hevcMain10DecodeV3()
			req.Capabilities.Containers = []string{"mkv", "mp4"}
			req.ClientPlaybackContext.Device.Platform = tc.platform
			original := req.ClientPlaybackContext.Deliveries[DeliveryClassOriginalHTTPV3]
			original.ValidatedClaims = tc.claims
			req.ClientPlaybackContext.Deliveries[DeliveryClassOriginalHTTPV3] = original
			result := PlanPlaybackV3(PlannerInputV3{Request: req, RequestedFile: &file, EffectiveFile: &file, AudioTrackIndex: tc.selected, Settings: PlannerSettingsV3{TranscodeEnabled: true, Allow4KTranscode: true}, Registry: testTransformationRegistryV3()})
			if result.Plan == nil || result.Plan.Delivery != tc.want {
				t.Fatalf("want %s, got %s", tc.want, ExplainPlannerResultV3(result))
			}
			if remuxed := tc.want == DeliveryRemuxProgressiveV3; slices.Contains(result.AdaptationReasons, AdaptationAudioTrackSelection) != remuxed {
				t.Fatalf("adaptation reasons = %v", result.AdaptationReasons)
			}
		})
	}
}
