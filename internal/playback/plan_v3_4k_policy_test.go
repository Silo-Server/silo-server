package playback

import (
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/models"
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

// The media element and the browser decoder share the original file's
// capability lists. Neither can play every combination in their union.
func TestPlanPlaybackV3WebHEVCOriginalUsesOneDecoder(t *testing.T) {
	for _, tc := range []struct {
		name, container, audio string
		selected               int
		hdr                    bool
		want                   DeliveryV3
		convert                bool
	}{
		{"native MP4", "mp4", "aac", 0, false, DeliveryOriginalHTTPV3, false},
		{"engine-only container", "mkv", "aac", 0, false, DeliveryRemuxProgressiveV3, false},
		{"engine-only audio", "mp4", "truehd", 0, false, DeliveryRemuxProgressiveV3, true},
		{"alternate audio", "mp4", "aac", 1, false, DeliveryRemuxProgressiveV3, false},
		{"presenter exceeds decoder", "mp4", "aac", 0, true, DeliveryRemuxProgressiveV3, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file, req := declaredRemuxFixtureV3(models.AudioTrack{Codec: tc.audio, Channels: 2}, "aac", "hevc", "aac")
			file.Container, file.FilePath = tc.container, "/media/movie."+tc.container
			file.AudioTracks = append(file.AudioTracks, models.AudioTrack{Codec: "aac", Channels: 2})
			req.Capabilities.Containers = []string{"mp4", "mkv"}
			req.ClientPlaybackContext.Device.Platform = "web"
			direct := DeliveryCapabilityV3{
				Enabled: true, SupportedOnDevice: true, Containers: req.Capabilities.Containers,
				VideoCodecs: []string{"hevc"}, AudioDecodeCodecs: req.Capabilities.CodecsAudio,
				ValidatedClaims: []string{"software_hevc_1080p30_v1", "native_hevc_original_v1", ClaimClientSelectedAudioTrackV3},
			}
			if tc.hdr {
				file.VideoTracks[0].VideoRange, file.VideoTracks[0].VideoRangeType = "HDR", "HDR10"
				req.ClientPlaybackContext.Output.HDRDetails = &HDRCapabilitiesV3{HDR10: true}
				direct.HDRDetails = &HDRCapabilitiesV3{}
				direct.ValidatedClaims = append(direct.ValidatedClaims, "client_managed_dynamic_range_hevc_2160p30_v1")
			}
			req.ClientPlaybackContext.Deliveries[DeliveryClassOriginalHTTPV3] = direct
			result := PlanPlaybackV3(PlannerInputV3{
				Request: req, RequestedFile: file, EffectiveFile: file, AudioTrackIndex: tc.selected,
				Settings: PlannerSettingsV3{TranscodeEnabled: true}, Registry: testTransformationRegistryV3(),
			})
			if result.Plan == nil || result.Plan.Delivery != tc.want || result.TranscodeAudio != tc.convert ||
				result.Plan.EffectiveRecipe.VideoCodec != "hevc" {
				t.Fatalf("want %s with video copy and audio conversion %v, got %s", tc.want, tc.convert, ExplainPlannerResultV3(result))
			}
		})
	}
}

func TestPlanPlaybackV3WebSoftwareHEVCFallsBackAt4K(t *testing.T) {
	file, req := declaredRemuxFixtureV3(models.AudioTrack{Codec: "aac", Channels: 2}, "aac", "h264", "aac")
	req.ClientPlaybackContext.Device.Platform = "web"
	req.Capabilities.CodecsVideo = []string{"hevc", "h264"}
	req.Capabilities.CodecsAudio = []string{"aac", "vorbis"}
	progressive := req.ClientPlaybackContext.Deliveries[DeliveryClassProgressiveV3]
	progressive.VideoCodecs = []string{"h264"}
	req.ClientPlaybackContext.Deliveries[DeliveryClassProgressiveV3] = progressive
	req.ClientPlaybackContext.Deliveries[DeliveryClassOriginalHTTPV3] = DeliveryCapabilityV3{
		Enabled: true, SupportedOnDevice: true, Containers: []string{"mkv"},
		VideoCodecs: []string{"hevc"}, AudioDecodeCodecs: req.Capabilities.CodecsAudio,
		ValidatedClaims: []string{"software_hevc_2160p30_v1", "native_only_audio_vorbis_v1"},
	}
	input := PlannerInputV3{
		Request: req, RequestedFile: file, EffectiveFile: file,
		Settings: PlannerSettingsV3{TranscodeEnabled: true, Allow4KTranscode: true}, Registry: testTransformationRegistryV3(),
	}
	for _, tc := range []struct {
		width        int
		fps, audio   string
		nativeHeight int
		quality      string
		original     bool
	}{
		{3840, "30", "aac", 2160, "auto", true},
		{3840, "30", "aac", 1080, "auto", true}, // The threaded decoder can exceed the native ceiling.
		{3840, "30", "aac", 1080, "1080p", false},
		{3840, "30", "vorbis", 1080, "auto", false},
		{3840, "60", "aac", 1080, "auto", false},
		{3840, "30", "vorbis", 2160, "auto", false},
		{3840, "60", "aac", 2160, "auto", false},
		{0, "24", "aac", 2160, "auto", false}, // A resolution label does not prove coded dimensions.
	} {
		input.Request.Capabilities.MaxResolution = heightLabel(tc.nativeHeight)
		input.Request.QualityPreference = tc.quality
		file.AudioTracks[0].Codec, file.CodecAudio = tc.audio, tc.audio
		file.VideoTracks[0].Width, file.VideoTracks[0].FrameRate = tc.width, tc.fps
		plans, _ := replanChainV3(t, input)
		if tc.original && len(plans) > 0 && plans[0].Delivery == DeliveryOriginalHTTPV3 {
			plans = plans[1:]
		} else if tc.original {
			t.Fatalf("%+v: missing eligible software original", tc)
		}
		if len(plans) != 1 || plans[0].Delivery != DeliveryTranscodeHLSV3 || plans[0].EffectiveRecipe.VideoCodec != "h264" ||
			plans[0].EffectiveRecipe.Height == nil || *plans[0].EffectiveRecipe.Height != tc.nativeHeight {
			t.Errorf("%+v: expected only an H.264 fallback within the native limit, got %d candidate(s)", tc, len(plans))
		}
	}

	// A compact original can fit a bandwidth cap even when a 1080p encode
	// would exceed it. Only the fallback should step down the ladder.
	file.AudioTracks[0].Codec, file.CodecAudio = "aac", "aac"
	file.VideoTracks[0].Width, file.VideoTracks[0].FrameRate = 3840, "24"
	file.VideoTracks[0].Bitrate, file.Bitrate = 4000, 4200
	input.Request.QualityPreference = QualityAutoV3
	input.Request.Capabilities.MaxResolution = "1080p"
	input.Request.BandwidthCapKbps = new(5000)
	plans, _ := replanChainV3(t, input)
	if len(plans) != 2 || plans[0].Delivery != DeliveryOriginalHTTPV3 ||
		hasDegradationWarningV3(plans[0].DegradationWarnings, "bandwidth_cap_applied") ||
		plans[1].Delivery != DeliveryTranscodeHLSV3 || plans[1].EffectiveRecipe.Height == nil ||
		*plans[1].EffectiveRecipe.Height != 720 || !hasDegradationWarningV3(plans[1].DegradationWarnings, "bandwidth_cap_applied") {
		t.Fatal("expected the 4K original without a warning, then a capped 720p fallback")
	}
}
