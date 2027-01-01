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

// A file with dozens of audio tracks can exceed the link only because the
// original sends them all. Auto then copies the picture with the selected track
// rather than encode it, unless what is left does not fit either or the track
// rates cannot show that it does.
func TestAutoCopiesOneAudioTrackOverAnEncode(t *testing.T) {
	const fileKbps, audioKbps, tracks = 175_944, 2_300, 42
	const sentKbps = fileKbps - (tracks-1)*audioKbps
	fixture := func() PlannerInputV3 {
		input := bitratePolicyFixtureV3()
		input.Request.Capabilities.VideoDecode[0].MaxBitrateKbps = 200_000
		input.Request.QualityPreference = QualityAutoV3
		input.Request.BandwidthEstimateKbps = new(138_704)
		file := input.EffectiveFile
		file.Bitrate, file.VideoTracks[0].Bitrate = fileKbps, 0
		file.AudioTracks = slices.Repeat([]models.AudioTrack{{Codec: "aac", Channels: 2, Layout: "stereo", Bitrate: audioKbps}}, tracks)
		return input
	}
	copiedKeys := func(input *PlannerInputV3) {
		// Every packaging of the copy, as a client that failed on each reports.
		for range 8 {
			result := PlanPlaybackV3(*input)
			if result.Plan == nil || result.PlayMethod != PlayRemux {
				return
			}
			input.AttemptedKeys = append(input.AttemptedKeys, PlanAttemptKeyV3(*result.Plan, input.Request.ClientPlaybackContext.Output.OutputContextID, nil))
		}
	}
	for _, tt := range []struct {
		name   string
		mutate func(*PlannerInputV3)
		want   PlayMethod
	}{
		{name: "the other tracks make it too big", want: PlayRemux},
		{name: "a stalled link", want: PlayRemux, mutate: func(in *PlannerInputV3) {
			in.Request.BandwidthEstimateSource = BandwidthEstimateObservedRebufferV3
		}},
		{name: "the whole file fits", want: PlayDirect, mutate: func(in *PlannerInputV3) { in.Request.BandwidthEstimateKbps = new(220_000) }},
		{name: "no estimate", want: PlayDirect, mutate: func(in *PlannerInputV3) { in.Request.BandwidthEstimateKbps = nil }},
		{name: "a fixed quality", want: PlayTranscode, mutate: func(in *PlannerInputV3) { in.Request.QualityPreference = QualityRung1080pHighV3 }},
		{name: "one track does not fit either", want: PlayTranscode, mutate: func(in *PlannerInputV3) { in.Request.BandwidthEstimateKbps = new(100_000) }},
		{name: "track rates unknown", want: PlayTranscode, mutate: func(in *PlannerInputV3) {
			for i := range in.EffectiveFile.AudioTracks {
				in.EffectiveFile.AudioTracks[i].Bitrate = 0
			}
		}},
		{name: "implausible track rates", want: PlayTranscode, mutate: func(in *PlannerInputV3) {
			for i := range in.EffectiveFile.AudioTracks {
				in.EffectiveFile.AudioTracks[i].Bitrate = 4_000
			}
		}},
		{name: "a known video rate over the budget", want: PlayTranscode, mutate: func(in *PlannerInputV3) { in.EffectiveFile.VideoTracks[0].Bitrate = 120_000 }},
		{name: "viewer cap counts the whole file", want: PlayTranscode, mutate: func(in *PlannerInputV3) { in.Request.BandwidthCapKbps = new(100_000) }},
		{name: "server cap counts the whole file", want: PlayTranscode, mutate: func(in *PlannerInputV3) { in.ServerBitrateCapKbps = 100_000 }},
		{name: "the client failed on the copy", want: PlayTranscode, mutate: copiedKeys},
		{name: "the server refused the copy", want: PlayTranscode, mutate: func(in *PlannerInputV3) { in.SkipOptionalCopies = true }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			input := fixture()
			if tt.mutate != nil {
				tt.mutate(&input)
			}
			result := PlanPlaybackV3(input)
			if result.Plan == nil || result.PlayMethod != tt.want {
				t.Fatalf("want %s: %s", tt.want, ExplainPlannerResultV3(result))
			}
			if tt.want != PlayRemux {
				return
			}
			// A client steps down from this rate after a stall, so it must be
			// what the copy sends, and a refusal must leave the encode.
			reason := AdaptationBandwidthLimit
			if input.Request.BandwidthEstimateSource == BandwidthEstimateObservedRebufferV3 {
				reason = AdaptationBuffering
			}
			if got := optionalValueV3(result.Plan.EffectiveRecipe.BitrateKbps); got != sentKbps || !result.OptionalRoute() || !slices.Equal(result.AdaptationReasons, []string{reason}) {
				t.Fatalf("copy states %d kbps (optional %v) for %v, want %d for %s", got, result.OptionalRoute(), result.AdaptationReasons, sentKbps, reason)
			}
		})
	}

	// A client that cannot play the file as it is already gets the remux without
	// an estimate. After a stall it steps down from the stated rate, so stating
	// the whole file's would bring the same streams back.
	input := fixture()
	input.Request.BandwidthEstimateKbps = nil
	input.Request.Capabilities.Containers = []string{"mp4"}
	result := PlanPlaybackV3(input)
	if result.Plan == nil || result.PlayMethod != PlayRemux || optionalValueV3(result.Plan.EffectiveRecipe.BitrateKbps) != sentKbps {
		t.Fatalf("ordinary remux: %s states %v kbps, want %d", ExplainPlannerResultV3(result), result.Plan.EffectiveRecipe.BitrateKbps, sentKbps)
	}

	// A conversion for the sink can send more than the track it replaces, so it
	// has to fit as well.
	for estimateKbps, want := range map[int]PlayMethod{62_800: PlayTranscode, 65_000: PlayRemux} {
		file := surroundSourceFileV3("dts", 6, "5.1(side)")
		file.VideoTracks[0].Bitrate = 0
		file.AudioTracks = append(file.AudioTracks, models.AudioTrack{Codec: "truehd", Channels: 8, Bitrate: 10_000})
		request := surroundRequestV3("ac3", "eac3")
		request.BandwidthEstimateKbps = &estimateKbps
		if result := planSurroundV3(request, file, surroundRegistryV3()); result.PlayMethod != want {
			t.Fatalf("50000 kbps and a 640 kbps conversion on a %d kbps link: %s, want %s", estimateKbps, ExplainPlannerResultV3(result), want)
		}
	}
}
