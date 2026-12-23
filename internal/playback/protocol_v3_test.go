package playback

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/tonemap"
)

func hasDegradationWarningV3(warnings []DegradationWarningV3, code string) bool {
	for _, warning := range warnings {
		if warning.Code == code {
			return true
		}
	}
	return false
}

func TestReplanRequestV3OperationDefaultsAndValidates(t *testing.T) {
	request := replanFixtureV3("operation-0001")
	if request.EffectiveOperation() != ReplanOperationFailureRecoveryV3 {
		t.Fatalf("missing operation = %q", request.EffectiveOperation())
	}
	if err := request.Validate(); err != nil {
		t.Fatalf("backward-compatible default operation: %v", err)
	}

	request.Operation = ReplanOperationSeekReanchorV3
	request.Failure.Classification = ""
	if err := request.Validate(); err != nil {
		t.Fatalf("seek reanchor operation without fake failure: %v", err)
	}
	body, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	var wire map[string]any
	if err := json.Unmarshal(body, &wire); err != nil {
		t.Fatal(err)
	}
	if wire["operation"] != string(ReplanOperationSeekReanchorV3) {
		t.Fatalf("serialized operation = %#v", wire["operation"])
	}
	if _, ok := wire["failure"]; ok {
		t.Fatalf("seek reanchor serialized a synthetic failure = %#v", wire["failure"])
	}

	request.Operation = ReplanOperationSeekFailureRecoveryV3
	if err := request.Validate(); err == nil {
		t.Fatal("seek failure recovery without a classification was accepted")
	}
	request.Failure.Classification = "decoder_failure"
	if err := request.Validate(); err != nil {
		t.Fatalf("seek failure recovery operation: %v", err)
	}

	request.Operation = ReplanOperationTrackChangeV3
	request.Failure = FailureV3{}
	if err := request.Validate(); err != nil {
		t.Fatalf("track change without a failure classification: %v", err)
	}
	for _, operation := range []ReplanOperationV3{
		ReplanOperationTrackChangeV3,
		ReplanOperationQualityChangeV3,
		ReplanOperationOutputChangeV3,
	} {
		request.Operation = operation
		request.QualityPreference = "720p"
		request.Failure = FailureV3{Classification: "decoder_failure"}
		if err := request.Validate(); err == nil {
			t.Fatalf("%s with failure was accepted", operation)
		}
	}
	request.Failure = FailureV3{}

	request.Operation = ReplanOperationQualityChangeV3
	request.QualityPreference = ""
	if err := request.Validate(); err == nil {
		t.Fatal("quality change without a quality_preference was accepted")
	}
	request.QualityPreference = "720p"
	if err := request.Validate(); err != nil {
		t.Fatalf("quality change without a failure classification: %v", err)
	}

	request.Operation = ReplanOperationOutputChangeV3
	request.QualityPreference = ""
	if err := request.Validate(); err != nil {
		t.Fatalf("output change without a failure classification: %v", err)
	}

	request.Operation = "future_operation"
	if err := request.Validate(); err == nil {
		t.Fatal("unknown replan operation was accepted")
	}
}

// A file the scanner stored without any stream metadata is either waiting for
// its first probe or was rejected by ffprobe. Only the first is worth retrying.
func TestReplanRequestV3AcceptsASeekOriginOnlyOnASeekReanchor(t *testing.T) {
	for _, tc := range []struct {
		operation ReplanOperationV3
		from      float64
		wantOK    bool
	}{
		{ReplanOperationSeekReanchorV3, 0, true},
		{ReplanOperationSeekReanchorV3, -1, false},
		{ReplanOperationSeekReanchorV3, 31_536_001, false},
		{ReplanOperationTrackChangeV3, 12, false},
	} {
		request := replanFixtureV3("seek-from-0001")
		request.Operation, request.Failure, request.SeekFromSeconds = tc.operation, FailureV3{}, &tc.from
		if err := request.Validate(); (err == nil) != tc.wantOK {
			t.Errorf("%s from %v: err = %v, want accepted %v", tc.operation, tc.from, err, tc.wantOK)
		}
	}
}

func TestPlanPlaybackV3SeparatesUnprobedFromUnreadableSources(t *testing.T) {
	req := validStartRequestV3()
	settings := PlannerSettingsV3{TranscodeEnabled: true, Allow4KTranscode: true}
	bare := func() *models.MediaFile {
		return &models.MediaFile{ID: 7, FilePath: "/library/show/S01E03.mkv", FileSize: 0, SubtitleTracks: []models.SubtitleTrack{}}
	}

	unprobed := bare()
	result := PlanPlaybackV3(PlannerInputV3{Request: req, RequestedFile: unprobed, EffectiveFile: unprobed, AudioTrackIndex: 0, Settings: settings, Registry: testTransformationRegistryV3()})
	if result.Terminal == nil || result.Terminal.Reason != "source_metadata_incomplete" || !result.Terminal.Retryable {
		t.Fatalf("unprobed result = %s", ExplainPlannerResultV3(result))
	}

	failedAt := time.Date(2026, time.October, 2, 12, 1, 3, 0, time.UTC)
	rejected := bare()
	rejected.ProbeFailedAt = &failedAt
	result = PlanPlaybackV3(PlannerInputV3{Request: req, RequestedFile: rejected, EffectiveFile: rejected, AudioTrackIndex: 0, Settings: settings, Registry: testTransformationRegistryV3()})
	if result.Terminal == nil || result.Terminal.Reason != TerminalSourceUnreadableV3 || result.Terminal.Retryable {
		t.Fatalf("rejected result = %s", ExplainPlannerResultV3(result))
	}
	if result.Terminal.Message != TerminalSourceUnreadableMessageV3 {
		t.Fatalf("message = %q", result.Terminal.Message)
	}

	// The server bitrate cap renames refusals it causes; it must not claim
	// an unreadable file.
	result = PlanPlaybackV3(PlannerInputV3{Request: req, RequestedFile: rejected, EffectiveFile: rejected, AudioTrackIndex: 0, Settings: settings, Registry: testTransformationRegistryV3(), ServerBitrateCapKbps: 4000})
	if result.Terminal == nil || result.Terminal.Reason != TerminalSourceUnreadableV3 {
		t.Fatalf("capped rejected result = %s", ExplainPlannerResultV3(result))
	}

	// The effective file decides: a rejected requested file whose effective
	// version is readable plans normally.
	readable := detailedFixtureFileV3()
	result = PlanPlaybackV3(PlannerInputV3{Request: req, RequestedFile: rejected, EffectiveFile: readable, AudioTrackIndex: 0, Settings: settings, Registry: testTransformationRegistryV3()})
	if result.Terminal != nil && (result.Terminal.Reason == TerminalSourceUnreadableV3 || result.Terminal.Reason == "source_metadata_incomplete") {
		t.Fatalf("readable effective file result = %s", ExplainPlannerResultV3(result))
	}

	// A stale failure mark never hides metadata from a successful probe.
	probed := detailedFixtureFileV3()
	probed.ProbeFailedAt = &failedAt
	result = PlanPlaybackV3(PlannerInputV3{Request: req, RequestedFile: probed, EffectiveFile: probed, AudioTrackIndex: 0, Settings: settings, Registry: testTransformationRegistryV3()})
	if result.Terminal != nil && (result.Terminal.Reason == TerminalSourceUnreadableV3 || result.Terminal.Reason == "source_metadata_incomplete") {
		t.Fatalf("probed file with failure mark result = %s", ExplainPlannerResultV3(result))
	}
}

func TestPlanPlaybackV3Profile7UsesVersionedClientTransformationsOnSameFile(t *testing.T) {
	file := dv7WithELFixtureV3()
	req := validStartRequestV3()
	req.ClientFeatures = append(req.ClientFeatures, FeatureClientVideoTransforms)
	req.Capabilities.VideoDecode = hevcMain10DecodeV3()
	req.Capabilities.HDRDetails = &HDRCapabilitiesV3{HDR10: true, DolbyVisionProfiles: []int{8}}
	req.ClientPlaybackContext.Output.HDRDetails = req.Capabilities.HDRDetails
	direct := req.ClientPlaybackContext.Deliveries[DeliveryClassOriginalHTTPV3]
	direct.Transformations = []TransformationV3{
		{Name: ClientDV7ToDV81V3, Executor: "client", RecipeVersion: ClientDVTransformVersionV3},
		{Name: ClientDV7ToHDR10V3, Executor: "client", RecipeVersion: ClientDVTransformVersionV3},
	}
	req.ClientPlaybackContext.Deliveries[DeliveryClassOriginalHTTPV3] = direct

	first := PlanPlaybackV3(PlannerInputV3{Request: req, RequestedFile: file, EffectiveFile: file, AudioTrackIndex: 0, Settings: PlannerSettingsV3{TranscodeEnabled: true}, Registry: testTransformationRegistryV3()})
	if first.Plan == nil || first.Plan.Delivery != DeliveryOriginalHTTPV3 || first.Plan.EffectiveMediaFileID != file.ID || first.Plan.DecisionReason != "client_dv7_to_dv81" {
		t.Fatalf("first = %#v", first)
	}
	if got := first.Plan.Transformations; len(got) != 1 || got[0].Name != ClientDV7ToDV81V3 || got[0].Executor != "client" || got[0].RecipeVersion != "1" {
		t.Fatalf("first transformations = %#v", got)
	}

	failedKey := PlanAttemptKeyV3(*first.Plan, req.ClientPlaybackContext.Output.OutputContextID, nil)
	second := PlanPlaybackV3(PlannerInputV3{Request: req, RequestedFile: file, EffectiveFile: file, AudioTrackIndex: 0, Settings: PlannerSettingsV3{TranscodeEnabled: true}, Registry: testTransformationRegistryV3(), AttemptedKeys: []string{failedKey}})
	if second.Plan == nil || second.Plan.Delivery != DeliveryOriginalHTTPV3 || second.Plan.EffectiveMediaFileID != file.ID || second.Plan.DecisionReason != "client_dv7_to_hdr10" || !second.Plan.Claims.Video.HDR10 {
		t.Fatalf("second = %#v", second)
	}
}

func TestPlanPlaybackV3FallsBackFromProgressiveToHLSWithoutRepeatingKey(t *testing.T) {
	file := detailedFixtureFileV3()
	file.VideoTracks[0].VideoRange = "SDR"
	file.VideoTracks[0].VideoRangeType = "SDR"
	file.VideoTracks[0].ColorTransfer = "bt709"
	req := hdr10ClientRequestV3(false)
	req.Capabilities.Containers = []string{"mp4"}
	first := PlanPlaybackV3(PlannerInputV3{Request: req, RequestedFile: file, EffectiveFile: file, AudioTrackIndex: 0, Settings: PlannerSettingsV3{TranscodeEnabled: true, Allow4KTranscode: true}})
	if first.Plan == nil || first.Plan.Delivery != DeliveryRemuxProgressiveV3 {
		t.Fatalf("first = %s", ExplainPlannerResultV3(first))
	}
	failedKey := PlanAttemptKeyV3(*first.Plan, req.ClientPlaybackContext.Output.OutputContextID, nil)
	second := PlanPlaybackV3(PlannerInputV3{Request: req, RequestedFile: file, EffectiveFile: file, AudioTrackIndex: 0, Settings: PlannerSettingsV3{TranscodeEnabled: true, Allow4KTranscode: true}, AttemptedKeys: []string{failedKey}})
	if second.Plan == nil || second.Plan.Delivery != DeliveryRemuxHLSV3 || second.TargetVideoCodec != "copy" {
		t.Fatalf("second = %#v", second)
	}
	secondKey := PlanAttemptKeyV3(*second.Plan, req.ClientPlaybackContext.Output.OutputContextID, nil)
	third := PlanPlaybackV3(PlannerInputV3{Request: req, RequestedFile: file, EffectiveFile: file, AudioTrackIndex: 0, Settings: PlannerSettingsV3{TranscodeEnabled: true, Allow4KTranscode: true}, Registry: testTransformationRegistryV3(), AttemptedKeys: []string{failedKey, secondKey}})
	if third.Plan == nil || third.Plan.Delivery != DeliveryTranscodeHLSV3 || third.Plan.DecisionReason != "copy_routes_exhausted" {
		t.Fatalf("third = %#v", third)
	}
}

// A copy-unsafe source streams like any other: decoders that apply in-band
// parameter sets play its copy, and strict ones fail it and recover to the
// encode. Strict browsers get the encode on the first plan.
func TestPlanPlaybackV3CopyUnsafeSourceStillCopies(t *testing.T) {
	file := detailedFixtureFileV3()
	file.VideoTracks[0].VideoRange = "SDR"
	file.VideoTracks[0].VideoRangeType = "SDR"
	file.VideoTracks[0].ColorTransfer = "bt709"
	req := hdr10ClientRequestV3(false)
	req.Capabilities.Containers = []string{"mp4"}
	mtime := time.Date(2026, time.March, 4, 5, 6, 7, 0, time.UTC)
	multi := true
	scanSize := file.FileSize
	file.FileModifiedAt = &mtime
	file.MultiplePPS = &multi
	file.MultiplePPSScanSize = &scanSize
	file.MultiplePPSScanMtime = &mtime

	result := planFileV3(req, file)
	if result.Plan == nil || result.Plan.Delivery != DeliveryRemuxProgressiveV3 || !result.Plan.Source.VideoCopyUnsafe {
		t.Fatalf("result = %s, want the progressive copy of a source marked copy-unsafe", ExplainPlannerResultV3(result))
	}

	// A strict decoder fails every copy; its recovery walk reaches the encode.
	plans, _ := replanChainV3(t, PlannerInputV3{
		Request: req, RequestedFile: file, EffectiveFile: file, AudioTrackIndex: 0,
		Settings: PlannerSettingsV3{TranscodeEnabled: true, Allow4KTranscode: true}, Registry: testTransformationRegistryV3(),
	})
	var deliveries []DeliveryV3
	for _, plan := range plans {
		deliveries = append(deliveries, plan.Delivery)
	}
	t.Logf("recovery walk: %v", deliveries)
	firstEncode := slices.Index(deliveries, DeliveryTranscodeHLSV3)
	if firstEncode < 0 || !slices.Contains(deliveries[:firstEncode], DeliveryRemuxHLSV3) {
		t.Fatalf("recovery walk = %v, want both copy deliveries before the encode", deliveries)
	}

	// A browser whose decoder ignores in-band parameter sets gets the encode
	// up front, since every track or quality replan would fail the copies
	// again. Firefox decodes these sources and keeps the copy.
	for name, test := range map[string]struct {
		userAgent string
		want      DeliveryV3
	}{
		"safari":  {"Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/19.0 Safari/605.1.15", DeliveryTranscodeHLSV3},
		"chrome":  {"Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/150.0.0.0 Safari/537.36", DeliveryTranscodeHLSV3},
		"firefox": {"Mozilla/5.0 (Macintosh; Intel Mac OS X 10.15; rv:153.0) Gecko/20100101 Firefox/153.0", DeliveryRemuxProgressiveV3},
	} {
		web := req
		web.ClientPlaybackContext.Device = DeviceContextV3{Platform: "web", PlatformDetails: map[string]string{"user_agent": test.userAgent}}
		if result := planFileV3(web, file); result.Plan == nil || result.Plan.Delivery != test.want {
			t.Errorf("%s: result = %s, want %s", name, ExplainPlannerResultV3(result), test.want)
		}
		// An MP4 the browser could play as is fails there the same way.
		mp4 := *file
		mp4.Container = "mp4"
		want := test.want
		if want == DeliveryRemuxProgressiveV3 {
			want = DeliveryOriginalHTTPV3
		}
		if result := planFileV3(web, &mp4); result.Plan == nil || result.Plan.Delivery != want {
			t.Errorf("%s, mp4: result = %s, want %s", name, ExplainPlannerResultV3(result), want)
		}
	}
}

// TestPlanPlaybackV3ToneMapSettingsSelectValidatedExecutor verifies planning honors validated executor policy.
func TestPlanPlaybackV3ToneMapSettingsSelectValidatedExecutor(t *testing.T) {
	file := detailedFixtureFileV3()
	file.VideoTracks[0].ColorPrimaries = "bt2020"
	file.VideoTracks[0].ColorTransfer = "smpte2084"
	file.VideoTracks[0].ColorSpace = "bt2020nc"
	req := validStartRequestV3()
	req.QualityPreference = QualityRung2160pMediumV3
	registry := toneMapTestRegistryV3()
	capabilities := tonemap.Capabilities{
		{Mode: tonemap.ModeSoftware, Backend: "software", Filter: "tonemapx", SourceKinds: []tonemap.SourceKind{tonemap.SourcePQ, tonemap.SourceHLG}},
		{Mode: tonemap.ModeHardware, Backend: "qsv", Filter: "tonemap_opencl", SourceKinds: []tonemap.SourceKind{tonemap.SourcePQ}},
	}
	tests := []struct {
		name     string
		hardware bool
		software bool
		wantMode tonemap.Mode
	}{
		{name: "disabled"},
		{name: "hardware only", hardware: true, wantMode: tonemap.ModeHardware},
		{name: "software only", software: true, wantMode: tonemap.ModeSoftware},
		{name: "hardware preferred", hardware: true, software: true, wantMode: tonemap.ModeHardware},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := PlanPlaybackV3(PlannerInputV3{
				Request: req, RequestedFile: file, EffectiveFile: file, AudioTrackIndex: 0,
				Settings: PlannerSettingsV3{TranscodeEnabled: true, Allow4KTranscode: true, HardwareToneMapEnabled: tt.hardware, SoftwareToneMapEnabled: tt.software},
				Registry: registry, ToneMapCapabilities: capabilities,
			})
			if tt.wantMode == "" {
				if result.Terminal == nil || result.Terminal.Reason != TerminalHDRTranscodeUnsupportedV3 {
					t.Fatalf("result = %s", ExplainPlannerResultV3(result))
				}
				return
			}
			if result.Plan == nil || result.ToneMapMode != tt.wantMode || result.ToneMapSourceKind != tonemap.SourcePQ {
				t.Fatalf("result = %#v", result)
			}
			if result.TargetResolution != "2160p" || result.TargetBitrateKbps != 20_000 || result.Plan.EffectiveRecipe.Height == nil || *result.Plan.EffectiveRecipe.Height != 2160 {
				t.Fatalf("4K Medium target = resolution %q bitrate %d recipe %#v", result.TargetResolution, result.TargetBitrateKbps, result.Plan.EffectiveRecipe)
			}
			if result.Plan.EffectiveRecipe.DynamicRange != DynamicRangeSDRV3 || !hasDegradationWarningV3(result.Plan.DegradationWarnings, DegradationWarningHDRToneMappedV3) {
				t.Fatalf("plan = %#v", result.Plan)
			}
			found := false
			for _, transformation := range result.Plan.Transformations {
				if transformation.Name == TransformationHDRToSDRToneMapV3 && transformation.RecipeVersion == TransformationHDRToSDRToneMapRecipeVersionV3 {
					found = true
				}
			}
			if !found {
				t.Fatalf("transformations = %#v", result.Plan.Transformations)
			}
		})
	}
}

func TestPlanPlaybackV3AdaptedRoutesPreservePGSCombinedInventory(t *testing.T) {
	file := detailedFixtureFileV3()
	for range 8 {
		file.ExternalSubtitles = append(file.ExternalSubtitles, models.ExternalSubtitle{Format: "srt"})
	}
	// The scanner index is the absolute probed stream index. The client-facing
	// combined ordinal is 8, while ffmpeg addresses this first embedded
	// subtitle as 0:s:0 (transport index 0).
	file.SubtitleTracks = []models.SubtitleTrack{{Index: 4, Codec: "hdmv_pgs_subtitle"}}

	req := hdr10ClientRequestV3(true)
	for _, deliveryClass := range []string{DeliveryClassOriginalHTTPV3, DeliveryClassProgressiveV3, DeliveryClassHLSV3} {
		delivery := req.ClientPlaybackContext.Deliveries[deliveryClass]
		delivery.Subtitles.EmbeddedBitmap = true
		req.ClientPlaybackContext.Deliveries[deliveryClass] = delivery
	}
	selectedIndex := 8
	req.SubtitleTrackIndex = &selectedIndex
	req.SubtitleTrackID = TrackIDV3(file.ID, "subtitle", selectedIndex)

	input := PlannerInputV3{
		Request: req, RequestedFile: file, EffectiveFile: file, AudioTrackIndex: 0,
		Settings: PlannerSettingsV3{TranscodeEnabled: true, Allow4KTranscode: true}, Registry: testTransformationRegistryV3(),
	}
	direct := PlanPlaybackV3(input)
	if direct.Plan == nil || direct.Plan.Delivery != DeliveryOriginalHTTPV3 {
		t.Fatalf("direct plan = %#v", direct)
	}
	input.AttemptedKeys = []string{PlanAttemptKeyV3(*direct.Plan, req.ClientPlaybackContext.Output.OutputContextID, nil)}
	progressive := PlanPlaybackV3(input)
	if progressive.Plan == nil || progressive.Plan.Delivery != DeliveryRemuxProgressiveV3 {
		t.Fatalf("progressive fallback = %#v", progressive)
	}
	input.AttemptedKeys = append(input.AttemptedKeys, PlanAttemptKeyV3(*progressive.Plan, req.ClientPlaybackContext.Output.OutputContextID, nil))
	hls := PlanPlaybackV3(input)
	if hls.Plan == nil || hls.Plan.Delivery != DeliveryRemuxHLSV3 {
		t.Fatalf("HLS fallback = %#v", hls)
	}
	file.VideoTracks[0].VideoRange = "SDR"
	file.VideoTracks[0].VideoRangeType = "SDR"
	file.VideoTracks[0].ColorTransfer = "bt709"
	input.Request.QualityPreference = "1080p"
	input.AttemptedKeys = nil
	transcode := PlanPlaybackV3(input)
	if transcode.Plan == nil || transcode.Plan.Delivery != DeliveryTranscodeHLSV3 {
		t.Fatalf("transcode route = %#v", transcode)
	}

	for name, result := range map[string]PlannerResultV3{"progressive": progressive, "HLS": hls, "transcode": transcode} {
		if result.SubtitleTrackIndex != selectedIndex || result.SubtitleTransportTrackIndex != 0 {
			t.Errorf("%s subtitle selection = combined %d / transport %d, want 8 / 0", name, result.SubtitleTrackIndex, result.SubtitleTransportTrackIndex)
		}
		inventory := result.Plan.Subtitle.Inventory
		if len(inventory) != 9 {
			t.Errorf("%s inventory = %+v, want all 9 combined ordinals", name, inventory)
			continue
		}
		selected := inventory[selectedIndex]
		if selected.CombinedIndex != selectedIndex || selected.TrackID != req.SubtitleTrackID || selected.Source != SubtitleSourceEmbeddedV3 || selected.Codec != "hdmv_pgs_subtitle" || selected.Delivery != SubtitleDeliverySidecarV3 {
			t.Errorf("%s selected inventory entry = %+v", name, selected)
		}
	}
}

func TestSubtitleBurnInUsesEmbeddedOrdinalAndRejectsUnsupportedSources(t *testing.T) {
	file := detailedFixtureFileV3()
	file.ExternalSubtitles = []models.ExternalSubtitle{{Format: "ass"}}
	file.SubtitleTracks = []models.SubtitleTrack{{Codec: "hdmv_pgs_subtitle"}}
	req := validStartRequestV3()
	embeddedCombinedIndex := 1
	req.SubtitleTrackIndex = &embeddedCombinedIndex
	req.SubtitleTrackID = TrackIDV3(file.ID, "subtitle", embeddedCombinedIndex)
	result := ResolveSubtitlePolicyV3(file, req, true, DeliveryClassOriginalHTTPV3, nil, 0, nil)
	if !result.RequiresBurn || result.SelectedIndex != 1 || result.TransportIndex != 0 {
		t.Fatalf("embedded burn-in result = %#v", result)
	}

	externalIndex := 0
	req.SubtitleTrackIndex = &externalIndex
	req.SubtitleTrackID = TrackIDV3(file.ID, "subtitle", externalIndex)
	req.SubtitleFidelityPreference = SubtitleFidelityPreserveV3
	result = ResolveSubtitlePolicyV3(file, req, true, DeliveryClassOriginalHTTPV3, nil, 0, nil)
	if result.Terminal == nil || result.Terminal.Reason != "subtitle_burn_in_source_unsupported" {
		t.Fatalf("external burn-in result = %#v", result)
	}
}

func TestResolveQualityPolicyV3HonorsBandwidthCapInAllModes(t *testing.T) {
	source := SourceDescriptorV3{Width: 3840, Height: 2160, BitrateKbps: 20_000}
	cap := 5_000

	req := validStartRequestV3()
	req.QualityPreference = "original"
	req.BandwidthCapKbps = &cap
	result := ResolveQualityPolicyV3(req, source)
	if !result.RequiresTranscode || result.Height != 720 || result.Reason != "quality_bandwidth_cap" || result.ExplicitRung {
		t.Fatalf("original over cap = %#v", result)
	}
	if !hasDegradationWarningV3(result.Warnings, "bandwidth_cap_applied") {
		t.Fatalf("missing cap warning: %#v", result.Warnings)
	}

	lowBitrateSource := SourceDescriptorV3{Width: 1920, Height: 1080, BitrateKbps: 4_000}
	result = ResolveQualityPolicyV3(req, lowBitrateSource)
	if !result.PreservesSource || result.RequiresTranscode || len(result.Warnings) != 0 {
		t.Fatalf("original under cap = %#v", result)
	}

	req.QualityPreference = "1080p"
	result = ResolveQualityPolicyV3(req, source)
	// The cap reaches 1080p Low, so the resolution stays and only the
	// bitrate drops to the cap.
	if result.Height != 1080 || result.BitrateKbps != cap || result.Reason != "quality_bandwidth_cap" || !result.ExplicitRung || !result.RequiresTranscode {
		t.Fatalf("fixed rung over cap = %#v", result)
	}
	if !hasDegradationWarningV3(result.Warnings, "bandwidth_cap_applied") {
		t.Fatalf("missing cap warning: %#v", result.Warnings)
	}

	req.QualityPreference = "480p"
	result = ResolveQualityPolicyV3(req, source)
	if result.Height != 480 || result.Reason != "quality_fixed_rung" || hasDegradationWarningV3(result.Warnings, "bandwidth_cap_applied") {
		t.Fatalf("fixed rung under cap = %#v", result)
	}

	req.QualityPreference = "auto"
	result = ResolveQualityPolicyV3(req, source)
	if !result.RequiresTranscode || result.Height != 720 || result.PreservesSource {
		t.Fatalf("auto with cap = %#v", result)
	}
}

func TestStartRequestV3ValidationBoundsInnerLists(t *testing.T) {
	longValue := strings.Repeat("x", 65)
	cases := []struct {
		name   string
		mutate func(*StartRequestV3)
	}{
		{"video_decode_profile_count", func(r *StartRequestV3) {
			r.Capabilities.VideoDecode = []VideoDecodeCapabilityV3{{Codec: "h264", Hardware: true, Profiles: make([]string, 65)}}
		}},

		{"capability_dolby_vision_profiles", func(r *StartRequestV3) {
			r.Capabilities.HDRDetails = &HDRCapabilitiesV3{DolbyVisionProfiles: make([]int, 17)}
		}},

		{"invalid_dolby_vision_profile_level", func(r *StartRequestV3) {
			r.Capabilities.HDRDetails = &HDRCapabilitiesV3{DolbyVisionProfileLevels: []DolbyVisionProfileCapabilityV3{{Profile: 8, MaxLevel: 14}}}
		}},
		{"duplicate_dolby_vision_profile_level", func(r *StartRequestV3) {
			r.Capabilities.HDRDetails = &HDRCapabilitiesV3{DolbyVisionProfileLevels: []DolbyVisionProfileCapabilityV3{{Profile: 8, MaxLevel: 6}, {Profile: 8, MaxLevel: 7}}}
		}},

		{"invalid_dv8_base_layer_compatibility_id", func(r *StartRequestV3) {
			delivery := r.ClientPlaybackContext.Deliveries[DeliveryClassOriginalHTTPV3]
			delivery.DV8BaseLayerCompatibilityIDs = []int{16}
			r.ClientPlaybackContext.Deliveries[DeliveryClassOriginalHTTPV3] = delivery
		}},
		{"delivery_container_length", func(r *StartRequestV3) {
			delivery := r.ClientPlaybackContext.Deliveries[DeliveryClassOriginalHTTPV3]
			delivery.Containers = []string{longValue}
			r.ClientPlaybackContext.Deliveries[DeliveryClassOriginalHTTPV3] = delivery
		}},

		{"audio_track_id_length", func(r *StartRequestV3) {
			r.AudioTrackID = strings.Repeat("a", 129)
		}},
		{"native_subtitle_limitation_count", func(r *StartRequestV3) {
			setNativeSubtitleLimitationsV3(r, make([]string, 17))
		}},
	}
	for _, value := range cases {
		t.Run(value.name, func(t *testing.T) {
			req := validStartRequestV3()
			value.mutate(&req)
			if _, err := req.NormalizeAndValidate(); err == nil {
				t.Fatal("oversized capability accepted")
			}
		})
	}
}

// setNativeSubtitleLimitationsV3 gives r an otherwise valid original_http
// native_embedded entry with these limitations.
func setNativeSubtitleLimitationsV3(r *StartRequestV3, limitations []string) {
	delivery := r.ClientPlaybackContext.Deliveries[DeliveryClassOriginalHTTPV3]
	delivery.Subtitles.NativeEmbedded = []NativeEmbeddedSubtitleCapabilityV3{{Container: "mkv", Codecs: []string{"subrip"}, TrackIdentity: "container_track_id", Limitations: limitations}}
	r.ClientPlaybackContext.Deliveries[DeliveryClassOriginalHTTPV3] = delivery
}

// The media element and the browser engine share a codec list. A working
// 10-bit AV1 decoder must not opt an 8-bit-only HEVC decoder into HDR.
func TestPlanPlaybackV3ManagedRangeFollowsSourceCodec(t *testing.T) {
	req := clientManagedSDRRequestV3()
	req.ClientPlaybackContext.Device.Platform = "web"
	req.Capabilities.CodecsVideo = []string{"hevc", "av1"}
	direct := req.ClientPlaybackContext.Deliveries[DeliveryClassOriginalHTTPV3]
	direct.VideoCodecs = req.Capabilities.CodecsVideo
	direct.ValidatedClaims = []string{"client_managed_dynamic_range_av1_v1"}
	req.ClientPlaybackContext.Deliveries[DeliveryClassOriginalHTTPV3] = direct

	file := detailedFixtureFileV3()
	if result := planFileV3(req, file); result.Plan != nil {
		t.Fatalf("HEVC inherited AV1 presentation: %s", ExplainPlannerResultV3(result))
	}
	file.CodecVideo, file.VideoTracks[0].Codec = "av1", "av1"
	result := planFileV3(req, file)
	if result.Plan == nil || result.Plan.Delivery != DeliveryOriginalHTTPV3 ||
		result.Plan.DecisionReason != decisionReasonClientManagedDynamicRangeV3 {
		t.Fatalf("want managed AV1, got %s", ExplainPlannerResultV3(result))
	}
}

// A browser that only decodes a codec in MediaSource lists it at the
// device level and on HLS. Empty lists must keep it off the media element.
func TestPlanPlaybackV3ExplicitEmptyCodecLists(t *testing.T) {
	file := detailedFixtureFileV3()
	file.VideoTracks[0].VideoRange, file.VideoTracks[0].VideoRangeType = "SDR", "SDR"
	file.AudioTracks[0].Codec = "eac3"
	for _, empty := range []string{"audio", "video"} {
		req := clientManagedSDRRequestV3()
		req.ClientPlaybackContext.Device.Platform = "web"
		req.Capabilities.CodecsAudio = []string{"eac3"}
		for class, delivery := range req.ClientPlaybackContext.Deliveries {
			delivery.Features = []string{"explicit_codec_lists_v1"}
			delivery.VideoCodecs = []string{"hevc"}
			delivery.AudioDecodeCodecs = []string{"eac3"}
			if class != DeliveryClassHLSV3 {
				if empty == "audio" {
					delivery.AudioDecodeCodecs = nil
				} else {
					delivery.VideoCodecs = nil
				}
			}
			req.ClientPlaybackContext.Deliveries[class] = delivery
		}
		result := planFileV3(req, file)
		if result.Plan == nil || result.Plan.Delivery != DeliveryRemuxHLSV3 || result.TranscodeAudio {
			t.Errorf("empty %s lists: want HLS copy, got %s", empty, ExplainPlannerResultV3(result))
		}
	}
}

func TestPlanPlaybackV3WebNativeHDR10BeforeManagedCopy(t *testing.T) {
	for _, tc := range []struct {
		name, audio    string
		hdr, nativeHLS bool
		want           DeliveryV3
	}{
		{"HDR native MP4", "aac", true, false, DeliveryRemuxProgressiveV3},
		{"native HLS keeps E-AC-3 on SDR", "eac3", false, true, DeliveryRemuxHLSV3},
		{"native HLS would convert audio", "truehd", true, true, DeliveryOriginalHTTPV3},
		{"SDR with AAC", "aac", false, true, DeliveryOriginalHTTPV3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file := detailedFixtureFileV3()
			file.AudioTracks[0].Codec = tc.audio
			req := clientManagedSDRRequestV3()
			req.ClientPlaybackContext.Device.Platform = "web"
			req.Capabilities.HDR = tc.hdr
			req.Capabilities.CodecsAudio = []string{tc.audio}
			hdr := &HDRCapabilitiesV3{HDR10: true}
			req.ClientPlaybackContext.Output.HDRDetails = hdr
			direct := req.ClientPlaybackContext.Deliveries[DeliveryClassOriginalHTTPV3]
			direct.AudioDecodeCodecs = req.Capabilities.CodecsAudio
			direct.ValidatedClaims = []string{"client_managed_dynamic_range_hevc_v1"}
			req.ClientPlaybackContext.Deliveries[DeliveryClassOriginalHTTPV3] = direct
			class := DeliveryClassProgressiveV3
			if tc.nativeHLS {
				class = DeliveryClassHLSV3
			}
			native := DeliveryCapabilityV3{
				Enabled: true, SupportedOnDevice: true, VideoCodecs: []string{"hevc"},
				AudioDecodeCodecs: []string{"aac", "eac3"}, HDRDetails: hdr, Features: []string{"explicit_codec_lists_v1"},
			}
			if tc.nativeHLS {
				native.Features = append(native.Features, ClientNativeHLSPlaybackV3)
			}
			req.ClientPlaybackContext.Deliveries = map[string]DeliveryCapabilityV3{DeliveryClassOriginalHTTPV3: direct, class: native}
			result := planFileV3(req, file)
			if result.Plan == nil || result.Plan.Delivery != tc.want || result.TranscodeAudio {
				t.Fatalf("want %s with original audio, got %s", tc.want, ExplainPlannerResultV3(result))
			}
		})
	}
}

func validStartRequestV3() StartRequestV3 {
	return StartRequestV3{
		ProtocolVersion:            ProtocolV3,
		ClientFeatures:             []string{FeaturePlaybackPlanV3},
		FileID:                     42,
		ProfileID:                  "profile-1",
		PlaybackAttemptID:          "attempt-0001",
		QualityPreference:          "original",
		SubtitleFidelityPreference: SubtitleFidelityCompatibleV3,
		Capabilities:               ClientCodecCapabilitiesV3{VideoEvidence: EvidenceExactV3, AudioEvidence: EvidenceExactV3, CodecsVideo: []string{"hevc"}, CodecsAudio: []string{"aac"}, Containers: []string{"mkv"}, MaxResolution: "2160p"},
		ClientPlaybackContext: ClientPlaybackContextV3{ProtocolVersion: ProtocolV3, FormFactor: "tv", AppVersion: "test", Device: DeviceContextV3{Platform: "android", OSVersion: "15"}, Output: OutputContextV3{OutputContextID: "route-1"}, Deliveries: map[string]DeliveryCapabilityV3{
			DeliveryClassOriginalHTTPV3: {Enabled: true, SupportedOnDevice: true, Subtitles: DeliverySubtitleCapabilitiesV3{EmbeddedText: true, SidecarText: true}},
			DeliveryClassProgressiveV3:  {Enabled: true, SupportedOnDevice: true},
			DeliveryClassHLSV3:          {Enabled: true, SupportedOnDevice: true},
		}},
	}
}

func detailedFixtureFileV3() *models.MediaFile {
	return &models.MediaFile{ID: 42, FilePath: "/media/movie.mkv", Container: "mkv", CodecVideo: "hevc", CodecAudio: "aac", Resolution: "2160p", Bitrate: 60_000, AudioChannels: 2, VideoTracks: []models.VideoTrack{{Codec: "hevc", Profile: "Main 10", Level: 153, Width: 3840, Height: 2160, FrameRate: "24000/1001", Bitrate: 60_000, BitDepth: 10, VideoRange: "HDR", VideoRangeType: "HDR10", ColorRange: "tv"}}, AudioTracks: []models.AudioTrack{{Codec: "aac", Channels: 2, Layout: "stereo"}}}
}

func testTransformationRegistryV3() *TransformationRegistryV3 {
	return NewTransformationRegistryV3([]TransformationSpecV3{
		{Name: "audio_to_aac", Available: true},
		{Name: "video_to_h264", Available: true},
		{Name: "server_dv7_to_hdr10", Available: true},
	})
}

// replanFixtureV3 is a valid failure-recovery replan of validStartRequestV3
// whose replan, plan and plan-attempt ids carry the given suffix.
func replanFixtureV3(id string) ReplanRequestV3 {
	start := validStartRequestV3()
	return ReplanRequestV3{
		ProtocolVersion:       ProtocolV3,
		PlaybackAttemptID:     start.PlaybackAttemptID,
		ReplanRequestID:       "replan-" + id,
		FailedPlanID:          "plan:" + id,
		PlanAttemptID:         "plan-attempt-" + id,
		PlanAttemptKey:        "v3:0000000000000001",
		AttemptCount:          1,
		QualityPreference:     start.QualityPreference,
		Failure:               FailureV3{Classification: "parser_failure"},
		Capabilities:          start.Capabilities,
		ClientPlaybackContext: start.ClientPlaybackContext,
	}
}

// hevcMain10DecodeV3 is an exact hardware HEVC Main 10 decoder that covers
// the 4K detailedFixtureFileV3 source.
func hevcMain10DecodeV3() []VideoDecodeCapabilityV3 {
	return []VideoDecodeCapabilityV3{{Codec: "hevc", Profiles: []string{"main 10"}, Levels: []int{153}, BitDepths: []int{10}, MaxWidth: 3840, MaxHeight: 2160, MaxFrameRate: 60, MaxBitrateKbps: 80_000, Hardware: true}}
}

// hdr10ClientRequestV3 is validStartRequestV3 with hevcMain10DecodeV3 and
// HDR10 capability; withOutput also declares an HDR10 output.
func hdr10ClientRequestV3(withOutput bool) StartRequestV3 {
	req := validStartRequestV3()
	req.Capabilities.VideoDecode = hevcMain10DecodeV3()
	req.Capabilities.HDRDetails = &HDRCapabilitiesV3{HDR10: true}
	if withOutput {
		req.ClientPlaybackContext.Output.HDRDetails = &HDRCapabilitiesV3{HDR10: true}
	}
	return req
}

// toneMapTestRegistryV3 advertises the versioned AAC, H.264 and HDR-to-SDR
// tone-map recipes.
func toneMapTestRegistryV3() *TransformationRegistryV3 {
	return NewTransformationRegistryV3([]TransformationSpecV3{
		{Name: TransformationAudioToAACV3, RecipeVersion: TransformationAudioToAACRecipeVersionV3, Available: true},
		{Name: TransformationVideoToH264V3, RecipeVersion: TransformationVideoToH264RecipeVersionV3, Available: true},
		{Name: TransformationHDRToSDRToneMapV3, RecipeVersion: TransformationHDRToSDRToneMapRecipeVersionV3, Available: true},
	})
}

// declaredRemuxFixtureV3 returns an SDR HEVC source with one audio track and a
// declared-evidence request that decodes AAC and the track's codec, offers no
// original_http, and limits progressive to mp4/HEVC and HLS to hlsVideo.
func declaredRemuxFixtureV3(track models.AudioTrack, progressiveAudio, hlsVideo, hlsAudio string) (*models.MediaFile, StartRequestV3) {
	file := detailedFixtureFileV3()
	file.CodecAudio = track.Codec
	file.VideoTracks[0].VideoRange = "SDR"
	file.VideoTracks[0].VideoRangeType = "SDR"
	file.AudioTracks[0] = track

	req := validStartRequestV3()
	req.Capabilities.VideoEvidence = EvidenceDeclaredV3
	req.Capabilities.AudioEvidence = EvidenceDeclaredV3
	req.Capabilities.CodecsAudio = []string{"aac", track.Codec}
	delete(req.ClientPlaybackContext.Deliveries, DeliveryClassOriginalHTTPV3)
	progressive := req.ClientPlaybackContext.Deliveries[DeliveryClassProgressiveV3]
	progressive.Containers = []string{"mp4"}
	progressive.VideoCodecs = []string{"hevc"}
	progressive.AudioDecodeCodecs = []string{progressiveAudio}
	req.ClientPlaybackContext.Deliveries[DeliveryClassProgressiveV3] = progressive
	hls := req.ClientPlaybackContext.Deliveries[DeliveryClassHLSV3]
	hls.Containers = []string{"hls"}
	hls.VideoCodecs = []string{hlsVideo}
	hls.AudioDecodeCodecs = []string{hlsAudio}
	req.ClientPlaybackContext.Deliveries[DeliveryClassHLSV3] = hls
	return file, req
}

// clientManagedSDRRequestV3 is a declared-evidence request on an SDR output
// whose original_http delivery (mkv, HEVC, AAC) carries the client-managed
// dynamic-range claim.
func clientManagedSDRRequestV3() StartRequestV3 {
	request := validStartRequestV3()
	request.Capabilities.VideoEvidence = EvidenceDeclaredV3
	request.Capabilities.AudioEvidence = EvidenceDeclaredV3
	request.Capabilities.HDR = false
	request.Capabilities.HDRDetails = &HDRCapabilitiesV3{}
	request.ClientPlaybackContext.Output.HDRDetails = &HDRCapabilitiesV3{}
	direct := request.ClientPlaybackContext.Deliveries[DeliveryClassOriginalHTTPV3]
	direct.Containers = []string{"mkv"}
	direct.VideoCodecs = []string{"hevc"}
	direct.AudioDecodeCodecs = []string{"aac"}
	direct.HDRDetails = &HDRCapabilitiesV3{}
	direct.ValidatedClaims = []string{ClaimClientManagedDynamicRangeV3}
	request.ClientPlaybackContext.Deliveries[DeliveryClassOriginalHTTPV3] = direct
	return request
}

// dv7WithELFixtureV3 is the 4K fixture as a Dolby Vision Profile 7 source
// whose enhancement layer type is unknown.
func dv7WithELFixtureV3() *models.MediaFile {
	file := detailedFixtureFileV3()
	file.VideoTracks[0].DVProfile = 7
	file.VideoTracks[0].DVBLCompatID = 1
	file.VideoTracks[0].DVELPresent = true
	file.VideoTracks[0].DVEnhancementLayer = "unknown"
	file.VideoTracks[0].VideoRange = "DolbyVision"
	file.VideoTracks[0].VideoRangeType = "DOVIWithEL"
	return file
}

// planFileV3 plans req against file with transcoding (4K included) enabled
// and the standard test registry.
func planFileV3(req StartRequestV3, file *models.MediaFile) PlannerResultV3 {
	return PlanPlaybackV3(PlannerInputV3{Request: req, RequestedFile: file, EffectiveFile: file, AudioTrackIndex: 0, Settings: PlannerSettingsV3{TranscodeEnabled: true, Allow4KTranscode: true}, Registry: testTransformationRegistryV3()})
}

// availableQualities must publish useful same-class bitrate steps and every
// lower resolution step alongside the source-preserving "original" entry, and
// shrink to "original" alone when the transcode route cannot execute.
func TestPlanPlaybackV3PublishesAvailableQualities(t *testing.T) {
	file := detailedFixtureFileV3()
	file.VideoTracks[0].VideoRange = "SDR"
	file.VideoTracks[0].VideoRangeType = "SDR"
	file.VideoTracks[0].BitDepth = 8
	req := validStartRequestV3()
	req.Capabilities.VideoDecode = []VideoDecodeCapabilityV3{{Codec: "hevc", Profiles: []string{"main 10"}, Levels: []int{153}, BitDepths: []int{8}, MaxWidth: 3840, MaxHeight: 2160, MaxFrameRate: 60, MaxBitrateKbps: 80_000, Hardware: true}}

	result := planFileV3(req, file)
	if result.Plan == nil {
		t.Fatalf("result = %s", ExplainPlannerResultV3(result))
	}
	labels := make([]string, 0, len(result.Plan.AvailableQualities))
	for _, quality := range result.Plan.AvailableQualities {
		labels = append(labels, quality.Label)
	}
	want := []string{
		"original",
		QualityRung2160pHighV3, QualityRung2160pMediumV3, QualityRung2160pLowV3,
		QualityRung1080pHighV3, QualityRung1080pMediumV3, QualityRung1080pLowV3,
		QualityRung720pHighV3, QualityRung720pMediumV3, QualityRung720pLowV3,
		"480p", QualityRung480pLowV3, QualityRung360pV3,
	}
	if !reflect.DeepEqual(labels, want) {
		t.Fatalf("labels = %v, want %v", labels, want)
	}
	if !result.Plan.AvailableQualities[0].PreservesSource || result.Plan.AvailableQualities[0].Height != 2160 {
		t.Fatalf("original entry = %#v", result.Plan.AvailableQualities[0])
	}
	if got := result.Plan.AvailableQualities[2]; got.BitrateKbps != 20_000 || got.DisplayName != "4K Medium" {
		t.Fatalf("4K Medium = %#v", got)
	}

	// Without an HLS delivery the ladder cannot execute: menu shrinks to
	// original only.
	noHLS := validStartRequestV3()
	noHLS.Capabilities.VideoDecode = req.Capabilities.VideoDecode
	delete(noHLS.ClientPlaybackContext.Deliveries, DeliveryClassHLSV3)
	result = PlanPlaybackV3(PlannerInputV3{Request: noHLS, RequestedFile: file, EffectiveFile: file, AudioTrackIndex: 0, Settings: PlannerSettingsV3{TranscodeEnabled: true, Allow4KTranscode: true}, Registry: testTransformationRegistryV3()})
	if result.Plan == nil || len(result.Plan.AvailableQualities) != 1 || result.Plan.AvailableQualities[0].Label != "original" {
		t.Fatalf("no-HLS qualities = %#v (%s)", result.Plan, ExplainPlannerResultV3(result))
	}
}

// A 4K version that may not be transcoded offers the qualities its
// lower-resolution version serves: that version as it is, then the rungs a
// transcode of it can reach. Original stays the 4K version.
func TestAvailableQualitiesV3LowerVersionServes4KWithout4KTranscode(t *testing.T) {
	requested := SourceDescriptorV3{VideoCodec: "hevc", Width: 3840, Height: 2160, BitrateKbps: 69_000, DynamicRange: DynamicRangeHDR10V3}
	lower := SourceDescriptorV3{VideoCodec: "h264", Width: 1920, Height: 1080, BitrateKbps: 26_000, DynamicRange: DynamicRangeSDRV3}
	input := PlannerInputV3{
		Request:      validStartRequestV3(),
		Settings:     PlannerSettingsV3{TranscodeEnabled: true, HardwareToneMapEnabled: true},
		LowerVersion: &LowerVersionV3{Requested: requested, Lower: lower},
	}
	labels := func(qualities []AvailableQualityV3) []string {
		out := make([]string, 0, len(qualities))
		for _, quality := range qualities {
			out = append(out, quality.Label)
		}
		return out
	}

	// The planner may be planning either version; the menu is the same.
	for _, source := range []SourceDescriptorV3{requested, lower} {
		got := availableQualitiesV3(input, source)
		want := []string{
			QualityOriginalV3, "1080p",
			QualityRung1080pHighV3, QualityRung1080pMediumV3, QualityRung1080pLowV3,
			QualityRung720pHighV3, QualityRung720pMediumV3, QualityRung720pLowV3,
			"480p", QualityRung480pLowV3, QualityRung360pV3,
		}
		if !reflect.DeepEqual(labels(got), want) {
			t.Fatalf("labels = %v, want %v", labels(got), want)
		}
		if got[0].Height != 2160 || got[0].BitrateKbps != 69_000 || !got[0].PreservesSource {
			t.Fatalf("original entry = %#v, want the 4K version", got[0])
		}
		if got[1] != (AvailableQualityV3{Label: "1080p", DisplayName: "1080p", Height: 1080, BitrateKbps: 26_000}) {
			t.Fatalf("lower version entry = %#v", got[1])
		}
	}

	// A viewer who may not transcode can still switch to the lower version.
	restricted := input
	restricted.Settings.ViewerTranscodeDisabled = true
	if got := labels(availableQualitiesV3(restricted, requested)); !reflect.DeepEqual(got, []string{QualityOriginalV3, "1080p"}) {
		t.Fatalf("restricted viewer labels = %v", got)
	}

	// The 4K source's own ladder applies whenever the lower version is not
	// how lower qualities are reached.
	for name, mutate := range map[string]func(*PlannerInputV3){
		"4K transcode allowed": func(in *PlannerInputV3) { in.Settings.Allow4KTranscode = true },
		"transcode disabled":   func(in *PlannerInputV3) { in.Settings.TranscodeEnabled = false },
		"no HLS": func(in *PlannerInputV3) {
			in.Request = validStartRequestV3()
			delete(in.Request.ClientPlaybackContext.Deliveries, DeliveryClassHLSV3)
		},
	} {
		changed := input
		mutate(&changed)
		withoutLower := changed
		withoutLower.LowerVersion = nil
		if got, want := availableQualitiesV3(changed, requested), availableQualitiesV3(withoutLower, requested); !reflect.DeepEqual(got, want) {
			t.Fatalf("%s: qualities = %v, want the source ladder %v", name, labels(got), labels(want))
		}
	}
}

func audioOnlyFixtureFileV3() *models.MediaFile {
	return &models.MediaFile{ID: 77, BaseType: "audiobook", FilePath: "/media/audiobook.m4b", Container: "mp4", CodecAudio: "aac", Bitrate: 128, AudioChannels: 2, Duration: 39_600, AudioTracks: []models.AudioTrack{{Codec: "aac", Channels: 2, Layout: "stereo"}}}
}

func TestPlanPlaybackV3NonDefaultAudioSelectionRequiresScopedOriginalClaim(t *testing.T) {
	file := detailedFixtureFileV3()
	file.VideoTracks[0].VideoRange = "SDR"
	file.VideoTracks[0].VideoRangeType = "SDR"
	file.AudioTracks = []models.AudioTrack{
		{Codec: "aac", Channels: 2, Layout: "stereo", Default: true},
		{Codec: "aac", Channels: 2, Layout: "stereo"},
	}
	req := validStartRequestV3()
	req.Capabilities.VideoDecode = hevcMain10DecodeV3()

	result := PlanPlaybackV3(PlannerInputV3{Request: req, RequestedFile: file, EffectiveFile: file, AudioTrackIndex: 1, Settings: PlannerSettingsV3{TranscodeEnabled: true, Allow4KTranscode: true}, Registry: testTransformationRegistryV3()})
	if result.Plan == nil || result.Plan.Delivery != DeliveryRemuxProgressiveV3 || result.PlayMethod != PlayRemux || result.TranscodeAudio {
		t.Fatalf("result = %s", ExplainPlannerResultV3(result))
	}
	packaged := req.ClientPlaybackContext.Deliveries[DeliveryClassProgressiveV3]
	packaged.ValidatedClaims = append(packaged.ValidatedClaims, ClaimClientSelectedAudioTrackV3)
	req.ClientPlaybackContext.Deliveries[DeliveryClassProgressiveV3] = packaged
	result = PlanPlaybackV3(PlannerInputV3{Request: req, RequestedFile: file, EffectiveFile: file, AudioTrackIndex: 1, Settings: PlannerSettingsV3{TranscodeEnabled: true, Allow4KTranscode: true}, Registry: testTransformationRegistryV3()})
	if result.Plan == nil || result.Plan.Delivery != DeliveryRemuxProgressiveV3 {
		t.Fatalf("packaged claim leaked into original eligibility: %s", ExplainPlannerResultV3(result))
	}
	direct := req.ClientPlaybackContext.Deliveries[DeliveryClassOriginalHTTPV3]
	direct.ValidatedClaims = append(direct.ValidatedClaims, ClaimClientSelectedAudioTrackV3)
	req.ClientPlaybackContext.Deliveries[DeliveryClassOriginalHTTPV3] = direct
	result = PlanPlaybackV3(PlannerInputV3{Request: req, RequestedFile: file, EffectiveFile: file, AudioTrackIndex: 1, Settings: PlannerSettingsV3{TranscodeEnabled: true, Allow4KTranscode: true}, Registry: testTransformationRegistryV3()})
	if result.Plan == nil || result.Plan.Delivery != DeliveryOriginalHTTPV3 || result.PlayMethod != PlayDirect || result.TranscodeAudio {
		t.Fatalf("claimed original selection = %s", ExplainPlannerResultV3(result))
	}
	if result.Plan.SelectedTracks.Audio == nil || result.Plan.SelectedTracks.Audio.Index == nil || *result.Plan.SelectedTracks.Audio.Index != 1 {
		t.Fatalf("selected audio = %#v", result.Plan.SelectedTracks.Audio)
	}
}

func androidMedia3FFmpegFixtureV3(
	formFactor string,
	audioTracks []models.AudioTrack,
	audioDecodeCodecs []string,
	maxChannels int,
) (*models.MediaFile, StartRequestV3) {
	file := &models.MediaFile{
		ID: 42, FilePath: "/media/movie.mkv", Container: "mkv", CodecVideo: "h264",
		CodecAudio: audioTracks[0].Codec, Resolution: "1080p", Bitrate: 12_000,
		AudioChannels: audioTracks[0].Channels,
		VideoTracks: []models.VideoTrack{{
			Codec: "h264", Profile: "High", Level: 41, Width: 1920, Height: 1080,
			FrameRate: "24000/1001", Bitrate: 12_000, BitDepth: 8, VideoRange: "SDR", VideoRangeType: "SDR",
		}},
		AudioTracks: audioTracks,
	}
	request := validStartRequestV3()
	request.FileID = file.ID
	request.Capabilities = ClientCodecCapabilitiesV3{
		VideoEvidence: EvidenceExactV3, AudioEvidence: EvidenceExactV3,
		CodecsVideo: []string{"h264"}, CodecsVideoHardware: []string{"h264"},
		CodecsAudio: audioDecodeCodecs, Containers: []string{"mkv", "matroska", "m3u8", "hls"},
		MaxResolution: "1080p",
		VideoDecode: []VideoDecodeCapabilityV3{{
			Codec: "h264", Profiles: []string{"high"}, Levels: []int{41}, BitDepths: []int{8},
			MaxWidth: 1920, MaxHeight: 1080, MaxFrameRate: 60, MaxBitrateKbps: 40_000, Hardware: true,
		}},
	}
	request.ClientPlaybackContext = ClientPlaybackContextV3{
		ProtocolVersion: ProtocolV3, FormFactor: formFactor, AppVersion: "1.0.0", AppBuild: "16", AppChannel: "beta",
		Device: DeviceContextV3{
			Platform: "android", OSVersion: "16", Manufacturer: "Android", Model: "Media3 device",
			PlatformDetails: map[string]string{"sdk_int": "36", "abis": "arm64-v8a"},
		},
		Output: OutputContextV3{CurrentSink: "local_output", SinkType: "local", OutputContextID: "route-1"},
		Deliveries: map[string]DeliveryCapabilityV3{
			DeliveryClassOriginalHTTPV3: {
				Enabled: true, SupportedOnDevice: true, Containers: []string{"mkv", "matroska"},
				VideoCodecs: []string{"h264"}, AudioDecodeCodecs: audioDecodeCodecs, MaxChannels: intPointerV3(maxChannels),
				Subtitles: DeliverySubtitleCapabilitiesV3{EmbeddedText: true, SidecarText: true, EmbeddedBitmap: true, SidecarBitmap: true},
				Features:  []string{"track_switching", "buffer_reporting"}, AuthHeaderRefresh: true,
				ValidatedClaims: []string{ClaimClientSelectedAudioTrackV3},
			},
			DeliveryClassProgressiveV3: {
				Enabled: false, SupportedOnDevice: false, FailureReason: "disabled_pending_seekable_transport",
				Containers:  []string{"mp4", "m4v", "webm", "mkv", "matroska"},
				VideoCodecs: []string{"h264"}, AudioDecodeCodecs: audioDecodeCodecs, MaxChannels: intPointerV3(maxChannels),
			},
			DeliveryClassHLSV3: {
				Enabled: true, SupportedOnDevice: true, Containers: []string{"m3u8", "hls"},
				VideoCodecs: []string{"h264"}, AudioDecodeCodecs: audioDecodeCodecs, MaxChannels: intPointerV3(maxChannels),
				Subtitles: DeliverySubtitleCapabilitiesV3{EmbeddedText: true, SidecarText: true, EmbeddedBitmap: true, SidecarBitmap: true},
				Features:  []string{"hls", ClientNativeHLSPlaybackV3, "track_switching", "buffer_reporting"}, AuthHeaderRefresh: true,
			},
		},
	}
	return file, request
}

func TestPlanPlaybackV3VideoRemuxHLSAudioCodecRouting(t *testing.T) {
	for _, test := range []struct {
		name               string
		hlsVideo           string
		wantDelivery       DeliveryV3
		wantTranscodeAudio bool
		wantAudioCodec     string
	}{
		{name: "HLS-only audio codec is preserved", hlsVideo: "hevc", wantDelivery: DeliveryRemuxHLSV3, wantAudioCodec: "copy"},
		{name: "progressive adapts when HLS video is unsupported", hlsVideo: "h264", wantDelivery: DeliveryRemuxProgressiveV3, wantTranscodeAudio: true, wantAudioCodec: "aac"},
	} {
		t.Run(test.name, func(t *testing.T) {
			file, req := declaredRemuxFixtureV3(models.AudioTrack{Codec: "eac3", Channels: 6, Layout: "5.1"}, "aac", test.hlsVideo, "eac3")

			result := PlanPlaybackV3(PlannerInputV3{
				Request: req, RequestedFile: file, EffectiveFile: file, AudioTrackIndex: 0,
				Settings: PlannerSettingsV3{TranscodeEnabled: true}, Registry: testTransformationRegistryV3(),
			})
			if result.Plan == nil || result.Plan.Delivery != test.wantDelivery || result.TranscodeAudio != test.wantTranscodeAudio || result.TargetAudioCodec != test.wantAudioCodec {
				t.Fatalf("result = %s", ExplainPlannerResultV3(result))
			}
		})
	}
}

// A container mismatch on decodable audio is a remux, not a conversion, and a
// client with neither route left gets an honest terminal. An audio-only file
// with no probed audio codec keeps its own metadata terminal.
func TestPlanPlaybackV3AudioOnlyRemuxesForeignContainerAndTerminals(t *testing.T) {
	file := audioOnlyFixtureFileV3()
	file.Container = "ogg"
	file.FilePath = "/media/audiobook.ogg"
	req := validStartRequestV3()
	req.FileID = file.ID
	req.Capabilities.Containers = []string{"mp4"}

	result := PlanPlaybackV3(PlannerInputV3{Request: req, RequestedFile: file, EffectiveFile: file, AudioTrackIndex: 0, Settings: PlannerSettingsV3{TranscodeEnabled: true}, Registry: testTransformationRegistryV3()})
	if result.Plan == nil || result.Plan.Delivery != DeliveryRemuxProgressiveV3 || result.TranscodeAudio {
		t.Fatalf("result = %s", ExplainPlannerResultV3(result))
	}
	if result.Plan.DecisionReason != "container_normalization" {
		t.Fatalf("decision reason = %q", result.Plan.DecisionReason)
	}

	progressiveless := validStartRequestV3()
	progressiveless.FileID = file.ID
	progressiveless.Capabilities.Containers = []string{"mkv"}
	delete(progressiveless.ClientPlaybackContext.Deliveries, DeliveryClassProgressiveV3)
	result = PlanPlaybackV3(PlannerInputV3{Request: progressiveless, RequestedFile: file, EffectiveFile: file, AudioTrackIndex: 0, Settings: PlannerSettingsV3{TranscodeEnabled: true}, Registry: testTransformationRegistryV3()})
	if result.Terminal == nil || result.Terminal.Reason != "adaptation_unavailable" {
		t.Fatalf("result = %s", ExplainPlannerResultV3(result))
	}

	unprobed := audioOnlyFixtureFileV3()
	unprobed.CodecAudio = ""
	unprobed.AudioTracks = nil
	result = PlanPlaybackV3(PlannerInputV3{Request: req, RequestedFile: unprobed, EffectiveFile: unprobed, AudioTrackIndex: 0, Settings: PlannerSettingsV3{TranscodeEnabled: true}, Registry: testTransformationRegistryV3()})
	if result.Terminal == nil || result.Terminal.Reason != "source_metadata_incomplete" {
		t.Fatalf("result = %s", ExplainPlannerResultV3(result))
	}
}
