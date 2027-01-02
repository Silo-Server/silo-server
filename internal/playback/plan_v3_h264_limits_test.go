package playback

import (
	"fmt"
	"testing"
)

// A rounded width can exceed the decoder limit by two pixels. In that
// case keep both the requested ceiling and the decoder's bitrate limit.
func TestTranscodeQualityDescribesEncodedFrame(t *testing.T) {
	for _, tc := range []struct {
		quality                              string
		sourceWidth, sourceHeight, fps       int
		maxWidth, maxHeight, maxFPS, maxKbps int
		width, height, kbps                  int
		active                               string
	}{
		{"480p", 1920, 1080, 24, 1920, 1080, 60, 8000, 854, 480, 1500, "480p"},
		{QualityRung480pLowV3, 1920, 1080, 24, 852, 480, 30, 600, 850, 478, 600, QualityRung480pLowV3},
		{QualityRung360pV3, 1920, 1078, 24, 640, 360, 30, 3000, 638, 358, 300, QualityRung360pV3},
		{QualityRung1080pLowV3, 1920, 1079, 24, 1920, 1080, 60, 8000, 1918, 1078, 3000, QualityRung1080pLowV3},
		{QualityRung2160pLowV3, 4096, 2161, 24, 4096, 2160, 30, 40000, 3840, 2026, 10000, QualityRung2160pLowV3},
		{"480p", 1912, 1080, 60, 1280, 640, 30, 900, 846, 478, 900, "480p"},
		{"480p", 1920, 1080, 24, 640, 360, 30, 300, 640, 360, 300, QualityRung360pV3},
		{"480p", 1920, 1080, 24, 640, 360, 30, 600, 640, 360, 600, "480p"},
		{QualityAutoV3, 1920, 1080, 24, 852, 480, 30, 600, 850, 478, 600, ""},
		{"480p", 1920, 1078, 24, 854, 480, 30, 1500, 852, 478, 1500, "480p"},
		{QualityRung720pMediumV3, 1920, 1918, 24, 720, 720, 30, 3000, 718, 718, 2000, QualityRung720pMediumV3},
	} {
		t.Run(tc.quality, func(t *testing.T) {
			in := hevcTranscodePlannerInputV3(false, false, false)
			in.Settings.Allow4KTranscode = true
			in.EffectiveFile.Bitrate = 30000
			track := &in.EffectiveFile.VideoTracks[0]
			track.Width, track.Height, track.Bitrate = tc.sourceWidth, tc.sourceHeight, 30000
			track.FrameRate = fmt.Sprintf("%d/1", tc.fps)
			in.Request.QualityPreference = tc.quality
			in.Request.Capabilities.CodecsVideo = []string{"h264"}
			in.Request.Capabilities.VideoEvidence = EvidenceExactV3
			in.Request.Capabilities.VideoDecode = []VideoDecodeCapabilityV3{{
				Codec: "h264", Profiles: []string{"high"}, BitDepths: []int{8}, Hardware: true,
				MaxWidth: tc.maxWidth, MaxHeight: tc.maxHeight, MaxFrameRate: float64(tc.maxFPS), MaxBitrateKbps: tc.maxKbps,
			}}
			result := PlanPlaybackV3(in)
			if result.Plan == nil || result.PlayMethod != PlayTranscode {
				t.Fatal(ExplainPlannerResultV3(result))
			}
			recipe := result.Plan.EffectiveRecipe
			if optionalValueV3(recipe.Width) != tc.width || optionalValueV3(recipe.Height) != tc.height || result.TargetResolution != heightLabel(tc.height) {
				t.Errorf("planned %dx%d at %q, want %dx%d", optionalValueV3(recipe.Width), optionalValueV3(recipe.Height), result.TargetResolution, tc.width, tc.height)
			}
			if result.Plan.ActiveQuality != tc.active {
				t.Errorf("active quality = %q, want %q", result.Plan.ActiveQuality, tc.active)
			}
			if result.TargetBitrateKbps != tc.kbps || optionalValueV3(recipe.BitrateKbps) != tc.kbps {
				t.Errorf("target and recipe bitrates = %d and %d, want %d", result.TargetBitrateKbps, optionalValueV3(recipe.BitrateKbps), tc.kbps)
			}
		})
	}
}

func TestH264TranscodeFitsDecoderLevel(t *testing.T) {
	for _, tc := range []struct {
		quality                               string
		sourceWidth, sourceHeight, sourceKbps int
		level, width, height, kbps            int
	}{
		{QualityAutoV3, 1080, 1920, 8000, 40, 1080, 1920, 8000},
		{QualityRung2160pHighV3, 3840, 1608, 30000, 41, 1920, 804, 6000},
		// A rung fits its 16:9 box even when the decoder takes a larger frame.
		{QualityRung1080pHighV3, 3840, 1600, 30000, 51, 1920, 800, 10000},
		{QualityRung1080pHighV3, 2048, 858, 30000, 51, 1920, 804, 10000},
		{QualityRung720pHighV3, 1280, 960, 30000, 51, 960, 720, 4000},
		{QualityRung360pV3, 3840, 1608, 30000, 22, 640, 268, 300},
		{QualityRung360pV3, 3840, 1608, 30000, 11, 268, 112, 240},
	} {
		in := hevcTranscodePlannerInputV3(false, false, false)
		in.Settings.Allow4KTranscode = true
		track := &in.EffectiveFile.VideoTracks[0]
		in.EffectiveFile.Bitrate = tc.sourceKbps
		track.Width, track.Height, track.Bitrate = tc.sourceWidth, tc.sourceHeight, tc.sourceKbps
		in.Request.QualityPreference = tc.quality
		in.Request.Capabilities.MaxResolution = ""
		in.Request.BandwidthEstimateKbps = nil
		in.Request.Capabilities.CodecsVideo = []string{"h264"}
		in.Request.Capabilities.VideoDecode = []VideoDecodeCapabilityV3{
			{Codec: "h264", Profiles: []string{"high"}, Levels: []int{tc.level}, BitDepths: []int{8}, Hardware: true},
			{Codec: "h264", Profiles: []string{"main"}, Levels: []int{51}, BitDepths: []int{8}, Hardware: true},
		}
		result := PlanPlaybackV3(in)
		if result.Plan == nil || result.TargetVideoCodec != "h264" {
			t.Fatal(ExplainPlannerResultV3(result))
		}
		recipe := result.Plan.EffectiveRecipe
		if optionalValueV3(recipe.Width) != tc.width || optionalValueV3(recipe.Height) != tc.height || result.TargetBitrateKbps != tc.kbps {
			t.Errorf("level %d received %dx%d at %d kbps, want %dx%d at %d", tc.level, optionalValueV3(recipe.Width), optionalValueV3(recipe.Height), result.TargetBitrateKbps, tc.width, tc.height, tc.kbps)
		}
	}
}

// A declared client's entries bound an encode as they bound a copy, whatever
// their hardware flag says. An entry without limits leaves the frame alone.
func TestDeclaredLimitsBoundH264Transcode(t *testing.T) {
	for _, tc := range []struct {
		name                string
		decoder             VideoDecodeCapabilityV3
		width, height, kbps int
	}{
		{"level only", VideoDecodeCapabilityV3{Levels: []int{41, 42}, Hardware: true}, 1920, 810, 6000},
		{"software size and bitrate", VideoDecodeCapabilityV3{MaxWidth: 1920, MaxHeight: 1080, MaxFrameRate: 30, MaxBitrateKbps: 5500}, 1920, 810, 5500},
		{"no limits", VideoDecodeCapabilityV3{BitDepths: []int{8}}, 2560, 1080, 8000},
		// Only the limit that can't be right is ignored.
		{"level 4 for 4.1", VideoDecodeCapabilityV3{Levels: []int{4}, MaxWidth: 1920, MaxHeight: 1080}, 1920, 810, 6000},
		{"bitrate in Mbps", VideoDecodeCapabilityV3{MaxBitrateKbps: 20}, 2560, 1080, 8000},
		{"rate without a size", VideoDecodeCapabilityV3{MaxFrameRate: 23.5}, 2560, 1080, 8000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := hevcTranscodePlannerInputV3(false, false, false)
			track := &in.EffectiveFile.VideoTracks[0]
			track.Width, track.Height = 2560, 1080
			tc.decoder.Codec = "h264"
			in.Request.QualityPreference = QualityAutoV3
			in.Request.Capabilities.VideoEvidence = EvidenceDeclaredV3
			in.Request.Capabilities.CodecsVideo = []string{"h264"}
			in.Request.Capabilities.VideoDecode = []VideoDecodeCapabilityV3{tc.decoder}
			result := PlanPlaybackV3(in)
			if result.Plan == nil || result.PlayMethod != PlayTranscode {
				t.Fatal(ExplainPlannerResultV3(result))
			}
			recipe := result.Plan.EffectiveRecipe
			if optionalValueV3(recipe.Width) != tc.width || optionalValueV3(recipe.Height) != tc.height || result.TargetBitrateKbps != tc.kbps {
				t.Errorf("planned %dx%d at %d kbps, want %dx%d at %d", optionalValueV3(recipe.Width), optionalValueV3(recipe.Height), result.TargetBitrateKbps, tc.width, tc.height, tc.kbps)
			}
		})
	}
}
