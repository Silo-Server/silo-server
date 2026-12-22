package playback

import (
	"slices"
	"testing"
)

func TestPlanPlaybackV3WebHigh10UsesOnlyCapableDeliveries(t *testing.T) {
	file := detailedFixtureFileV3()
	file.CodecVideo = "h264"
	video := &file.VideoTracks[0]
	video.Codec, video.Profile, video.Level = "h264", "High 10", 51
	video.VideoRange, video.VideoRangeType = "SDR", "SDR"
	req := validStartRequestV3()
	req.ClientPlaybackContext.Device.Platform = "web"
	req.Capabilities.VideoEvidence, req.Capabilities.AudioEvidence = EvidenceDeclaredV3, EvidenceDeclaredV3
	req.Capabilities.CodecsVideo = []string{"h264"}
	req.Capabilities.VideoDecode = []VideoDecodeCapabilityV3{{Codec: "h264", BitDepths: []int{8, 10}}}
	for _, high10 := range []DeliveryV3{DeliveryOriginalHTTPV3, DeliveryRemuxHLSV3} {
		for class, delivery := range req.ClientPlaybackContext.Deliveries {
			delivery.Features = []string{FeatureExplicitCodecListsV3}
			if class != DeliveryClassV3(high10) {
				delivery.Features = append(delivery.Features, FeatureH2648BitOnlyV3)
			}
			delivery.VideoCodecs, delivery.AudioDecodeCodecs = []string{"h264"}, []string{"aac"}
			req.ClientPlaybackContext.Deliveries[class] = delivery
		}
		plans, _ := replanChainV3(t, PlannerInputV3{
			Request: req, RequestedFile: file, EffectiveFile: file,
			Settings: PlannerSettingsV3{TranscodeEnabled: true, Allow4KTranscode: true}, Registry: testTransformationRegistryV3(),
		})
		var got []DeliveryV3
		for _, plan := range plans {
			got = append(got, plan.Delivery)
		}
		if !slices.Equal(got, []DeliveryV3{high10, DeliveryTranscodeHLSV3}) {
			t.Errorf("High 10 available on %s only, expected that copy then 8-bit transcode, got %v", high10, got)
		}
	}
	// Only the media element accepts High 10. It needs the MKV repackaged.
	direct := req.ClientPlaybackContext.Deliveries[DeliveryClassOriginalHTTPV3]
	direct.Features = []string{FeatureExplicitCodecListsV3}
	direct.ValidatedClaims = []string{"native_only_h264_high10_v1", ClaimClientSelectedAudioTrackV3}
	req.ClientPlaybackContext.Deliveries[DeliveryClassOriginalHTTPV3] = direct
	progressive := direct
	progressive.Containers = []string{"mp4"}
	progressive.ValidatedClaims = nil
	req.ClientPlaybackContext.Deliveries[DeliveryClassProgressiveV3] = progressive
	result := PlanPlaybackV3(PlannerInputV3{
		Request: req, RequestedFile: file, EffectiveFile: file, Registry: testTransformationRegistryV3(),
	})
	if result.Plan == nil || result.Plan.Delivery != DeliveryRemuxProgressiveV3 {
		t.Fatalf("native High 10 must start with the compatible remux, got %v", result.Plan)
	}
}

// Firefox decodes HEVC in its media element but not in WebCodecs. The engine's
// containers, audio decoders and track selector cannot help such an original.
func TestPlanPlaybackV3WebNativeOnlyHEVC(t *testing.T) {
	for _, tc := range []struct {
		name, container, audio string
		secondTrack, flagged   bool
		want                   DeliveryV3
	}{
		{"native file", "mp4", "aac", false, false, DeliveryOriginalHTTPV3},
		{"engine container", "mkv", "aac", false, false, DeliveryRemuxProgressiveV3},
		{"engine audio", "mp4", "truehd", false, false, DeliveryRemuxProgressiveV3},
		{"engine track selection", "mp4", "aac", true, false, DeliveryRemuxProgressiveV3},
		{"default track after the first", "mp4", "aac", true, true, DeliveryRemuxProgressiveV3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file := detailedFixtureFileV3()
			file.Container = tc.container
			video := &file.VideoTracks[0]
			video.VideoRange, video.VideoRangeType, video.ColorTransfer = "SDR", "SDR", "bt709"
			file.CodecAudio, file.AudioTracks[0].Codec = tc.audio, tc.audio
			audioIndex := 0
			if tc.secondTrack {
				second := file.AudioTracks[0]
				second.Default = tc.flagged
				file.AudioTracks = append(file.AudioTracks, second)
				audioIndex = 1
			}
			req := clientManagedSDRRequestV3()
			req.ClientPlaybackContext.Device.Platform = "web"
			req.Capabilities.Containers = []string{"mp4", "mkv"}
			req.Capabilities.CodecsAudio = []string{"aac", "truehd"}
			for class, delivery := range req.ClientPlaybackContext.Deliveries {
				delivery.Features = []string{FeatureExplicitCodecListsV3}
				delivery.VideoCodecs, delivery.AudioDecodeCodecs = []string{"hevc"}, []string{"aac"}
				delivery.ValidatedClaims = nil
				if class == DeliveryClassProgressiveV3 {
					delivery.Containers = []string{"mp4"}
				}
				if class == DeliveryClassOriginalHTTPV3 {
					delivery.Containers, delivery.AudioDecodeCodecs = []string{"mp4", "mkv"}, []string{"aac", "truehd"}
					delivery.ValidatedClaims = []string{"native_only_hevc_v1", ClaimClientSelectedAudioTrackV3}
				}
				req.ClientPlaybackContext.Deliveries[class] = delivery
			}
			result := PlanPlaybackV3(PlannerInputV3{
				Request: req, RequestedFile: file, EffectiveFile: file, AudioTrackIndex: audioIndex, Registry: testTransformationRegistryV3(),
			})
			if result.Plan == nil || result.Plan.Delivery != tc.want || result.Plan.EffectiveRecipe.VideoCodec != "hevc" {
				t.Fatalf("want %s with the HEVC video, got %s", tc.want, ExplainPlannerResultV3(result))
			}
			if slices.Contains(result.AdaptationReasons, AdaptationAudioTrackSelection) != tc.secondTrack {
				t.Fatalf("adaptation reasons = %v", result.AdaptationReasons)
			}
		})
	}
}

func TestPlanPlaybackV3DirectPlays4KWhen4KTranscodeDisabled(t *testing.T) {
	file := detailedFixtureFileV3()
	file.Resolution = "UHD"
	file.VideoTracks[0].VideoRange = "SDR"
	file.VideoTracks[0].VideoRangeType = "SDR"
	file.VideoTracks[0].ColorTransfer = "bt709"
	req := validStartRequestV3()
	req.Capabilities.VideoDecode = []VideoDecodeCapabilityV3{{
		Codec: "hevc", Profiles: []string{"main 10"}, Levels: []int{153}, BitDepths: []int{10},
		MaxWidth: 3840, MaxHeight: 2160, MaxFrameRate: 60, MaxBitrateKbps: 80_000, Hardware: true,
	}}
	direct := req.ClientPlaybackContext.Deliveries[DeliveryClassOriginalHTTPV3]
	direct.Containers = []string{"mkv"}
	direct.VideoCodecs = []string{"hevc"}
	direct.AudioDecodeCodecs = []string{"aac"}
	req.ClientPlaybackContext.Deliveries[DeliveryClassOriginalHTTPV3] = direct

	result := PlanPlaybackV3(PlannerInputV3{
		Request: req, RequestedFile: file, EffectiveFile: file, AudioTrackIndex: 0,
		Settings: PlannerSettingsV3{TranscodeEnabled: true, Allow4KTranscode: false}, Registry: testTransformationRegistryV3(),
	})
	if result.Plan == nil || result.Plan.Delivery != DeliveryOriginalHTTPV3 {
		t.Fatalf("a directly playable 4K source was blocked by the transcode policy: %s", ExplainPlannerResultV3(result))
	}
}
