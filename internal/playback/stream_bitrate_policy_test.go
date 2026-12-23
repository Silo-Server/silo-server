package playback

import (
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/models"
)

func bitratePolicyFixtureV3() PlannerInputV3 {
	file := detailedFixtureFileV3()
	file.Resolution = "1080p"
	file.Bitrate = 8_000
	file.VideoTracks[0].Width = 1920
	file.VideoTracks[0].Height = 1080
	file.VideoTracks[0].Bitrate = 7_800
	file.VideoTracks[0].BitDepth = 8
	file.VideoTracks[0].VideoRange = "SDR"
	file.VideoTracks[0].VideoRangeType = "SDR"
	file.VideoTracks[0].ColorTransfer = "bt709"
	req := validStartRequestV3()
	req.Capabilities.VideoDecode = []VideoDecodeCapabilityV3{{Codec: "hevc", Profiles: []string{"main 10"}, Levels: []int{153}, BitDepths: []int{8}, MaxWidth: 1920, MaxHeight: 1080, MaxFrameRate: 60, MaxBitrateKbps: 20_000, Hardware: true}}
	return PlannerInputV3{Request: req, RequestedFile: file, EffectiveFile: file, AudioTrackIndex: 0, Settings: PlannerSettingsV3{TranscodeEnabled: true, Allow4KTranscode: true}, Registry: testTransformationRegistryV3()}
}

// TestServerBitrateCapPolicy covers the server bitrate cap on the fixture's
// 1080p SDR source: whether the source total fits, which cap binds, the
// audio reserve, and the fail-closed terminals.
func TestServerBitrateCapPolicy(t *testing.T) {
	clientCap := func(kbps int) func(*PlannerInputV3) {
		return func(input *PlannerInputV3) { input.Request.BandwidthCapKbps = &kbps }
	}
	sourceBitrates := func(total, video int) func(*PlannerInputV3) {
		return func(input *PlannerInputV3) {
			input.EffectiveFile.Bitrate = total
			input.EffectiveFile.VideoTracks[0].Bitrate = video
		}
	}
	surround := func(input *PlannerInputV3) {
		input.EffectiveFile.AudioChannels, input.EffectiveFile.AudioTracks[0].Channels, input.EffectiveFile.AudioTracks[0].Layout = 6, 6, "5.1"
	}
	tests := []struct {
		name      string
		cap       int
		mutate    []func(*PlannerInputV3)
		method    PlayMethod // checked when set
		maxTotal  int        // video+audio target ceiling when set
		channels  int        // AAC output channels when set
		terminal  string
		retryable bool
	}{
		{name: "direct plays a source within the limit", cap: 10_000, method: PlayDirect},
		{name: "transcodes and budgets audio", cap: 4_000, method: PlayTranscode, maxTotal: 3_800},
		// The client's lower cap wins over the server cap.
		{name: "lower client cap is honored", cap: 4_000, mutate: []func(*PlannerInputV3){clientCap(2_000)}, maxTotal: 1_900},
		{name: "counts audio in the source total", cap: 4_000, mutate: []func(*PlannerInputV3){sourceBitrates(4_200, 3_900)}, method: PlayTranscode, maxTotal: 3_800},
		{name: "keeps 5.1 when its share allows", cap: 4_000, mutate: []func(*PlannerInputV3){surround}, channels: 6},
		// 142 kbps over six channels sounds worse than stereo.
		{name: "downmixes 5.1 under a low limit", cap: 600, mutate: []func(*PlannerInputV3){surround}, maxTotal: 570, channels: 2},
		{name: "unknown source total requires transcode", cap: 4_000, mutate: []func(*PlannerInputV3){sourceBitrates(0, 3_900)}, method: PlayTranscode},
		{name: "lower client cap against the source total", cap: 4_000, mutate: []func(*PlannerInputV3){sourceBitrates(2_300, 1_800), clientCap(2_000)}, method: PlayTranscode, maxTotal: 1_900},
		{name: "fails closed without transcode", cap: 4_000, mutate: []func(*PlannerInputV3){func(input *PlannerInputV3) {
			delete(input.Request.ClientPlaybackContext.Deliveries, DeliveryClassHLSV3)
		}}, terminal: TerminalBitratePolicyUnavailableV3},
		{name: "too low fails closed", cap: 100, terminal: TerminalBitratePolicyUnavailableV3},
		{name: "keeps a transient blocker retryable", cap: 4_000, mutate: []func(*PlannerInputV3){func(input *PlannerInputV3) {
			input.HLSVideoRegistry = func() *TransformationRegistryV3 { return NewTransformationRegistryV3(nil) }
		}}, terminal: TerminalBitratePolicyUnavailableV3, retryable: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			input := bitratePolicyFixtureV3()
			input.ServerBitrateCapKbps = tt.cap
			for _, mutate := range tt.mutate {
				mutate(&input)
			}
			result := PlanPlaybackV3(input)
			if tt.terminal != "" {
				if result.Terminal == nil || result.Terminal.Reason != tt.terminal || tt.retryable && !result.Terminal.Retryable {
					t.Fatalf("expected %s terminal (retryable %v): %s", tt.terminal, tt.retryable, ExplainPlannerResultV3(result))
				}
				return
			}
			if result.Plan == nil || tt.method != "" && result.PlayMethod != tt.method {
				t.Fatalf("expected %s: %s", tt.method, ExplainPlannerResultV3(result))
			}
			if tt.maxTotal > 0 && result.TargetBitrateKbps+result.TargetAudioBitrateKbps > tt.maxTotal {
				t.Fatalf("video/audio targets exceed reserved cap %d: %d + %d", tt.maxTotal, result.TargetBitrateKbps, result.TargetAudioBitrateKbps)
			}
			if tt.channels > 0 && (result.TargetAudioChannels != tt.channels || optionalValueV3(result.Plan.EffectiveRecipe.AudioChannels) != tt.channels) {
				t.Fatalf("AAC channels = %d (recipe %s) at %d kbps, want %d", result.TargetAudioChannels, optionalIntV3(result.Plan.EffectiveRecipe.AudioChannels), result.TargetAudioBitrateKbps, tt.channels)
			}
		})
	}
}

// Auto compares the link with the video, not with a file rate that dozens of
// audio tracks can double. A viewer's cap still counts everything that is sent.
func TestAutoBitrateLeavesOutAudioTracks(t *testing.T) {
	tests := []struct {
		name             string
		video, audioEach int
		capKbps          int
		want             PlayMethod
	}{
		{name: "video rate known", video: 78_000, want: PlayDirect},
		{name: "video rate from the audio rates", audioEach: 2_300, want: PlayRemux},
		{name: "no track rates", want: PlayTranscode},
		{name: "implausible audio rates", audioEach: 4_000, want: PlayTranscode},
		{name: "cap counts the audio", video: 78_000, capKbps: 100_000, want: PlayTranscode},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			input := bitratePolicyFixtureV3()
			input.Request.Capabilities.VideoDecode[0].MaxBitrateKbps = 200_000
			input.Request.QualityPreference = QualityAutoV3
			input.Request.BandwidthEstimateKbps = new(138_704)
			if tt.capKbps > 0 {
				input.Request.BandwidthCapKbps = &tt.capKbps
			}
			file := input.EffectiveFile
			file.Bitrate, file.VideoTracks[0].Bitrate = 175_944, tt.video
			for len(file.AudioTracks) < 42 {
				file.AudioTracks = append(file.AudioTracks, models.AudioTrack{Codec: "aac", Channels: 2, Layout: "stereo"})
			}
			for i := range file.AudioTracks {
				file.AudioTracks[i].Bitrate = tt.audioEach
			}
			if result := PlanPlaybackV3(input); result.Plan == nil || result.PlayMethod != tt.want {
				t.Fatalf("want %s: %s", tt.want, ExplainPlannerResultV3(result))
			}
		})
	}

	// A node reserves room for all a copy remux may send, audio included.
	remux := bitratePolicyFixtureV3()
	remux.EffectiveFile.Container = "mkv"
	remux.Request.Capabilities.Containers = []string{"mp4"}
	remux.Request.ClientPlaybackContext.Deliveries = map[string]DeliveryCapabilityV3{DeliveryClassHLSV3: {Enabled: true, SupportedOnDevice: true}}
	if result := PlanPlaybackV3(remux); result.Plan == nil || result.Plan.Delivery != DeliveryRemuxHLSV3 || result.TargetBitrateKbps != 8_000 {
		t.Fatalf("remux reserves %d kbps, want the file's 8000: %s", result.TargetBitrateKbps, ExplainPlannerResultV3(result))
	}

	// An explicit menu step sends a fitting source as it is, unless the cap
	// has no room for its audio.
	source := SourceDescriptorV3{VideoCodec: "h264", Width: 1920, Height: 1080, BitrateKbps: 9_000, fileBitrateKbps: 14_000}
	request := StartRequestV3{QualityPreference: QualityRung1080pHighV3, BandwidthCapKbps: new(10_000)}
	if quality := ResolveQualityPolicyV3(request, source); quality.PreservesSource || quality.BitrateKbps > 10_000 {
		t.Fatalf("1080p High over the cap = %+v, want an encode within it", quality)
	}
}

// planManyAudioV3 plans auto for 20 Mbps of video and 40 audio tracks of 750 kbps:
// 50 Mbps whole, 20.75 with one track.
func planManyAudioV3(estimateKbps int, mutate func(*PlannerInputV3)) (PlannerInputV3, PlannerResultV3) {
	input := bitratePolicyFixtureV3()
	input.Request.Capabilities.VideoDecode[0].MaxBitrateKbps = 200_000
	input.Request.QualityPreference = QualityAutoV3
	if estimateKbps > 0 {
		input.Request.BandwidthEstimateKbps = &estimateKbps
	}
	file := input.EffectiveFile
	file.Bitrate, file.VideoTracks[0].Bitrate = 50_000, 20_000
	file.AudioTracks = nil
	for range 40 {
		file.AudioTracks = append(file.AudioTracks, models.AudioTrack{Codec: "aac", Channels: 2, Layout: "stereo", Bitrate: 750})
	}
	if mutate != nil {
		mutate(&input)
	}
	return input, PlanPlaybackV3(input)
}

// Auto keeps the original file wherever leaving out audio tracks would not
// relieve the link or would change what the viewer gets.
func TestAutoKeepsTheOriginalWhenOneAudioTrackIsNoBetter(t *testing.T) {
	for _, tt := range []struct {
		name         string
		estimateKbps int
		mutate       func(*PlannerInputV3)
	}{
		{name: "whole file fits", estimateKbps: 63_000},
		{name: "one audio track", estimateKbps: 41_000, mutate: func(input *PlannerInputV3) {
			input.EffectiveFile.AudioTracks = input.EffectiveFile.AudioTracks[:1]
		}},
		{name: "other audio tracks are negligible", estimateKbps: 41_000, mutate: func(input *PlannerInputV3) {
			for i := range input.EffectiveFile.AudioTracks {
				input.EffectiveFile.AudioTracks[i].Bitrate = 32
			}
		}},
		{name: "video is unsafe to copy", estimateKbps: 41_000, mutate: func(input *PlannerInputV3) {
			video := &input.EffectiveFile.VideoTracks[0]
			video.Codec, video.Profile, video.Level, video.MultiplePPS = "h264", "High", 41, new(true)
			input.EffectiveFile.CodecVideo = "h264"
			input.Request.Capabilities.CodecsVideo = []string{"h264"}
			decode := &input.Request.Capabilities.VideoDecode[0]
			decode.Codec, decode.Profiles, decode.Levels = "h264", []string{"high"}, []int{41}
		}},
		{name: "no estimate"},
		{name: "fixed quality", estimateKbps: 41_000, mutate: func(input *PlannerInputV3) { input.Request.QualityPreference = "1080p" }},
		{name: "audio needs converting", estimateKbps: 41_000, mutate: func(input *PlannerInputV3) {
			input.Request.Capabilities.CodecsAudio = []string{"aac", "truehd"}
			for i := range input.EffectiveFile.AudioTracks {
				input.EffectiveFile.AudioTracks[i].Codec = "truehd"
			}
		}},
		{name: "subtitle is only native in the original", estimateKbps: 41_000, mutate: func(input *PlannerInputV3) {
			input.EffectiveFile.SubtitleTracks = []models.SubtitleTrack{{Codec: "ass", Language: "en"}}
			input.Request.SubtitleTrackIndex = new(0)
			original := input.Request.ClientPlaybackContext.Deliveries[DeliveryClassOriginalHTTPV3]
			original.Subtitles.ASSStyling = true
			input.Request.ClientPlaybackContext.Deliveries[DeliveryClassOriginalHTTPV3] = original
			for _, class := range []string{DeliveryClassProgressiveV3, DeliveryClassHLSV3} {
				delivery := input.Request.ClientPlaybackContext.Deliveries[class]
				delivery.Subtitles.SidecarText = true
				input.Request.ClientPlaybackContext.Deliveries[class] = delivery
			}
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if _, result := planManyAudioV3(tt.estimateKbps, tt.mutate); result.Plan == nil || result.Plan.Delivery != DeliveryOriginalHTTPV3 {
				t.Fatalf("want the original file: %s", ExplainPlannerResultV3(result))
			}
		})
	}
}

// When the link carries the video but not the whole file, auto copies the video
// and one audio track, and returns to the original once that has failed.
func TestAutoSendsOneAudioTrackWhenTheWholeFileDoesNotFit(t *testing.T) {
	input, result := planManyAudioV3(41_000, nil)
	if result.Plan == nil || result.PlayMethod != PlayRemux || result.TranscodeAudio || result.Plan.DecisionReason != decisionReasonSingleAudioV3 {
		t.Fatalf("want a copy remux for one audio track: %s", ExplainPlannerResultV3(result))
	}
	if !slices.Contains(result.AdaptationReasons, AdaptationBandwidthLimit) {
		t.Fatalf("adaptation reasons = %v, want the bandwidth limit", result.AdaptationReasons)
	}
	// Just enough for the video: the whole file would fit even less.
	if _, tight := planManyAudioV3(25_500, nil); tight.Plan == nil || tight.Plan.DecisionReason != decisionReasonSingleAudioV3 {
		t.Fatalf("want one audio track on a link that only fits the video: %s", ExplainPlannerResultV3(tight))
	}
	// An original the client cannot play leaves the remux required, not optional.
	if _, required := planManyAudioV3(41_000, func(input *PlannerInputV3) { input.Request.Capabilities.Containers = []string{"mp4"} }); required.PlayMethod != PlayRemux || IsOptionalRemuxV3(required.Plan) {
		t.Fatalf("want an ordinary remux: %s", ExplainPlannerResultV3(required))
	}
	// A stale tag far below the video's real rate must not shrink the reservation.
	if _, stale := planManyAudioV3(41_000, func(input *PlannerInputV3) { input.EffectiveFile.VideoTracks[0].Bitrate = 2_000 }); stale.Plan == nil || stale.Plan.Source.RemuxKbps(false) != 20_750 {
		t.Fatalf("want 20750 kbps from the file's and the other tracks' rates: %s", ExplainPlannerResultV3(stale))
	}
	// Without the video's own rate, nothing backs up what the audio tags claim.
	if _, untagged := planManyAudioV3(41_000, func(input *PlannerInputV3) { input.EffectiveFile.VideoTracks[0].Bitrate = 0 }); untagged.Plan == nil || untagged.Plan.Source.RemuxKbps(false) != 50_000 {
		t.Fatalf("want the whole file's 50000 kbps reserved: %s", ExplainPlannerResultV3(untagged))
	}
	// A server that cannot run one packaging moves to the next, not to the original.
	unroutable := input
	unroutable.RuleOut(*result.Plan)
	if next := PlanPlaybackV3(unroutable); next.Plan == nil || next.Plan.Delivery != DeliveryRemuxHLSV3 || next.Plan.DecisionReason != decisionReasonSingleAudioV3 {
		t.Fatalf("want the HLS packaging: %s", ExplainPlannerResultV3(next))
	}

	// The original follows one failed attempt, and a remux still follows that.
	for _, want := range []DeliveryV3{DeliveryOriginalHTTPV3, DeliveryRemuxHLSV3} {
		input.AttemptedKeys = append(input.AttemptedKeys, PlanAttemptKeyV3(*result.Plan, input.Request.ClientPlaybackContext.Output.OutputContextID, nil))
		if result = PlanPlaybackV3(input); result.Plan == nil || result.Plan.Delivery != want {
			t.Fatalf("after %d failures want %s: %s", len(input.AttemptedKeys), want, ExplainPlannerResultV3(result))
		}
	}
	if result.TargetBitrateKbps != 20_750 {
		t.Fatalf("HLS remux reserves %d kbps, want the video and one track", result.TargetBitrateKbps)
	}
}
