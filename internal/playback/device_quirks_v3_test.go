package playback

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/Silo-Server/silo-server/internal/models"
)

func TestAFTKRTHigh10OverrideIsExactAndPreservesVideo(t *testing.T) {
	file := &models.MediaFile{
		ID: 42, FilePath: "/media/high10.mkv", Container: "mkv", CodecVideo: "h264", CodecAudio: "aac",
		Resolution: "1080p", Bitrate: 12_000, AudioChannels: 2,
		VideoTracks: []models.VideoTrack{{Codec: "h264", Profile: "High 10", Level: 52, Width: 1920, Height: 1080, FrameRate: "24000/1001", Bitrate: 12_000, BitDepth: 10, VideoRange: "SDR", VideoRangeType: "SDR"}},
		AudioTracks: []models.AudioTrack{{Codec: "aac", Channels: 2, Layout: "stereo"}},
	}
	req := quirkRequestV3()
	req.Capabilities.Containers = []string{"mkv"}
	req.Capabilities.VideoDecode = []VideoDecodeCapabilityV3{{Codec: "h264", Profiles: []string{"high"}, Levels: []int{51}, BitDepths: []int{8}, MaxWidth: 1920, MaxHeight: 1080, MaxFrameRate: 60, MaxBitrateKbps: 20_000, Hardware: true}}

	result := PlanPlaybackV3(PlannerInputV3{Request: req, RequestedFile: file, EffectiveFile: file, AudioTrackIndex: 0, Settings: PlannerSettingsV3{TranscodeEnabled: true, Allow4KTranscode: false}, Registry: testTransformationRegistryV3()})
	if result.Plan == nil || result.Plan.Delivery != DeliveryOriginalHTTPV3 || result.PlayMethod != PlayDirect || len(result.Plan.AppliedQuirks) != 1 || result.Plan.AppliedQuirks[0].ID != QuirkFireTVAFTKRTHigh10V3 {
		t.Fatalf("result = %#v", result)
	}

	withoutFeature := req
	withoutFeature.ClientFeatures = []string{FeaturePlaybackPlanV3}
	withoutOptIn := PlanPlaybackV3(PlannerInputV3{Request: withoutFeature, RequestedFile: file, EffectiveFile: file, AudioTrackIndex: 0, Settings: PlannerSettingsV3{TranscodeEnabled: true, Allow4KTranscode: false}, Registry: testTransformationRegistryV3()})
	if withoutOptIn.Plan != nil && (withoutOptIn.Plan.Delivery == DeliveryOriginalHTTPV3 || len(withoutOptIn.Plan.AppliedQuirks) != 0) {
		t.Fatalf("unadvertised quirk applied: %#v", withoutOptIn.Plan)
	}

	req.ClientPlaybackContext.Device.Model = "AFTKA"
	withoutExactEvidence := PlanPlaybackV3(PlannerInputV3{Request: req, RequestedFile: file, EffectiveFile: file, AudioTrackIndex: 0, Settings: PlannerSettingsV3{TranscodeEnabled: true, Allow4KTranscode: false}, Registry: testTransformationRegistryV3()})
	if withoutExactEvidence.Plan != nil && withoutExactEvidence.Plan.Delivery == DeliveryOriginalHTTPV3 {
		t.Fatalf("untested model received override: %#v", withoutExactEvidence.Plan)
	}
}

func TestAFTKRTEAC3HLSCorrectionTranscodesAudioOnly(t *testing.T) {
	file := &models.MediaFile{
		ID: 42, FilePath: "/media/eac3.avi", Container: "avi", CodecVideo: "h264", CodecAudio: "eac3",
		Resolution: "1080p", Bitrate: 12_000, AudioChannels: 8,
		VideoTracks: []models.VideoTrack{{Codec: "h264", Profile: "High", Level: 42, Width: 1920, Height: 1080, FrameRate: "24", Bitrate: 12_000, BitDepth: 8, VideoRange: "SDR", VideoRangeType: "SDR"}},
		AudioTracks: []models.AudioTrack{{Codec: "eac3", Channels: 8, Layout: "7.1"}},
	}
	req := quirkRequestV3()
	req.Capabilities.Containers = []string{"mkv"}
	req.Capabilities.CodecsAudio = []string{"aac", "eac3"}
	req.Capabilities.VideoDecode = []VideoDecodeCapabilityV3{{Codec: "h264", Profiles: []string{"high"}, Levels: []int{42}, BitDepths: []int{8}, MaxWidth: 1920, MaxHeight: 1080, MaxFrameRate: 60, MaxBitrateKbps: 20_000, Hardware: true}}
	req.ClientPlaybackContext.Deliveries[DeliveryClassProgressiveV3] = DeliveryCapabilityV3{}

	result := PlanPlaybackV3(PlannerInputV3{Request: req, RequestedFile: file, EffectiveFile: file, AudioTrackIndex: 0, Settings: PlannerSettingsV3{TranscodeEnabled: true, Allow4KTranscode: false}, Registry: testTransformationRegistryV3()})
	if result.Plan == nil || result.Plan.Delivery != DeliveryRemuxHLSV3 || result.PlayMethod != PlayRemux || result.TargetVideoCodec != "copy" || !result.TranscodeAudio || result.TargetAudioCodec != "aac" || result.Plan.EffectiveRecipe.VideoCodec != "h264" {
		t.Fatalf("result = %#v", result)
	}
	if len(result.Plan.AppliedQuirks) != 1 || result.Plan.AppliedQuirks[0].ID != QuirkFireTVAFTKRTEAC3HLSV3 {
		t.Fatalf("quirks = %#v", result.Plan.AppliedQuirks)
	}
	wire, err := json.Marshal(result.Plan)
	if err != nil {
		t.Fatalf("marshal plan: %v", err)
	}
	if !bytes.Contains(wire, []byte(`"runtime_corrections":[]`)) {
		t.Fatalf("runtime corrections must remain an array: %s", wire)
	}

	req.ClientPlaybackContext.Device.Model = "AFTKA"
	withoutQuirk := PlanPlaybackV3(PlannerInputV3{Request: req, RequestedFile: file, EffectiveFile: file, AudioTrackIndex: 0, Settings: PlannerSettingsV3{TranscodeEnabled: true, Allow4KTranscode: false}, Registry: testTransformationRegistryV3()})
	if withoutQuirk.Plan == nil || withoutQuirk.Plan.Delivery != DeliveryRemuxHLSV3 {
		t.Fatalf("non-quirk HLS result = %#v", withoutQuirk)
	}
	wire, err = json.Marshal(withoutQuirk.Plan)
	if err != nil {
		t.Fatalf("marshal non-quirk plan: %v", err)
	}
	if !bytes.Contains(wire, []byte(`"applied_quirks":[]`)) || !bytes.Contains(wire, []byte(`"runtime_corrections":[]`)) {
		t.Fatalf("quirk fields must remain arrays: %s", wire)
	}
}

func TestDV8HDR10PlusCorrectionRequiresAdvertisedRuntime(t *testing.T) {
	file := detailedFixtureFileV3()
	file.VideoTracks[0].DVProfile = 8
	file.VideoTracks[0].DVBLCompatID = 1
	file.VideoTracks[0].HDR10Plus = true
	file.VideoTracks[0].VideoRange = "HDR"
	file.VideoTracks[0].VideoRangeType = "DOVI HDR10+"
	dv8Output := &HDRCapabilitiesV3{HDR10: true, HDR10Plus: true, DolbyVisionProfiles: []int{8}}
	philips := func(soc string) DeviceContextV3 {
		return DeviceContextV3{Platform: "android", Manufacturer: "TPV", Model: "Philips Google TV TA5", PlatformDetails: map[string]string{"sdk_int": "34", "soc_manufacturer": soc}}
	}

	for _, test := range []struct {
		name   string
		device DeviceContextV3
		quirk  string
	}{
		{name: "Fire TV", device: quirkRequestV3().ClientPlaybackContext.Device, quirk: QuirkFireTVDV8HDR10PlusV3},
		{name: "MediaTek TV", device: philips("Mediatek"), quirk: "android.mediatek.dv8_hdr10plus_sei_v1"},
		{name: "other SoC", device: philips("QTI")},
	} {
		t.Run(test.name, func(t *testing.T) {
			req := quirkRequestV3()
			req.ClientPlaybackContext.Device = test.device
			req.Capabilities.VideoDecode = hevcMain10DecodeV3()
			req.Capabilities.HDRDetails = dv8Output
			req.ClientPlaybackContext.Output.HDRDetails = dv8Output
			direct := req.ClientPlaybackContext.Deliveries[DeliveryClassOriginalHTTPV3]
			direct.Features = append(direct.Features, ClientDV8HDR10PlusSanitizerV3)
			req.ClientPlaybackContext.Deliveries[DeliveryClassOriginalHTTPV3] = direct

			result := PlanPlaybackV3(PlannerInputV3{Request: req, RequestedFile: file, EffectiveFile: file, AudioTrackIndex: 0, Settings: PlannerSettingsV3{TranscodeEnabled: true, Allow4KTranscode: false}, Registry: testTransformationRegistryV3()})
			if result.Plan == nil || result.Plan.Delivery != DeliveryOriginalHTTPV3 {
				t.Fatalf("result = %s", ExplainPlannerResultV3(result))
			}
			if test.quirk == "" {
				if len(result.Plan.AppliedQuirks) != 0 || len(result.Plan.RuntimeCorrections) != 0 {
					t.Fatalf("unexpected correction: quirks=%#v corrections=%v", result.Plan.AppliedQuirks, result.Plan.RuntimeCorrections)
				}
				return
			}
			if len(result.Plan.RuntimeCorrections) != 1 || result.Plan.RuntimeCorrections[0] != ClientDV8HDR10PlusSanitizerV3 || len(result.Plan.AppliedQuirks) != 1 || result.Plan.AppliedQuirks[0].ID != test.quirk {
				t.Fatalf("quirks=%#v corrections=%v, want %s", result.Plan.AppliedQuirks, result.Plan.RuntimeCorrections, test.quirk)
			}

			direct.Features = nil
			req.ClientPlaybackContext.Deliveries[DeliveryClassOriginalHTTPV3] = direct
			withoutRuntime := PlanPlaybackV3(PlannerInputV3{Request: req, RequestedFile: file, EffectiveFile: file, AudioTrackIndex: 0, Settings: PlannerSettingsV3{TranscodeEnabled: true, Allow4KTranscode: false}, Registry: testTransformationRegistryV3()})
			if withoutRuntime.Plan == nil || len(withoutRuntime.Plan.AppliedQuirks) != 0 || len(withoutRuntime.Plan.RuntimeCorrections) != 0 {
				t.Fatalf("unadvertised correction applied: %#v", withoutRuntime.Plan)
			}
		})
	}
}

func quirkRequestV3() StartRequestV3 {
	req := validStartRequestV3()
	req.ClientFeatures = append(req.ClientFeatures, FeatureDeviceQuirksV3)
	req.ClientPlaybackContext.Device = DeviceContextV3{Platform: "android", Manufacturer: "Amazon", Model: "AFTKRT", PlatformDetails: map[string]string{"sdk_int": "30"}}
	return req
}
