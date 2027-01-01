package playback

import (
	"cmp"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/Silo-Server/silo-server/internal/models"
)

// A candidate is one complete way to play the file: one option per dimension.
// The planner lists every candidate the facts allow, sorts the list by
// candidatePreferenceV3, and takes the first viable one that has not been
// attempted. Viability is checked lazily from the top, so a lookup that can
// reach pooled nodes or run FFmpeg runs only for a candidate that needs it.
// Each dimension's values are declared in preference order.
type candidateV3 struct {
	route    candidateRouteV3
	video    candidateVideoV3
	audio    candidateAudioV3
	delivery candidateDeliveryV3
	subtitle candidateSubtitleV3
}

type candidateRouteV3 int

const (
	// candidateSurroundBitstreamV3 is a copy-video HLS remux that converts a
	// surround track the client would decode to PCM into E-AC-3 or AC-3 5.1
	// its sink passes through (see surround_conversion_v3.go). It improves on
	// the original file, so it comes first.
	candidateSurroundBitstreamV3 candidateRouteV3 = iota
	candidateOriginalV3
	// Rank the web player's preferred native remuxes before the managed
	// original, and both before the remaining remuxes and any DV strip.
	candidateWebHDRV3
	candidateRemuxV3
	candidateTranscodeV3
)

type candidateVideoV3 int

const (
	candidateClientDV81V3 candidateVideoV3 = iota
	candidateClientHDR10V3
	candidateServerDV81V3
	candidateCopyV3
	candidateDVBaseLayerV3
	candidateClientManagedV3
	candidateServerStripV3
	candidateEncodeHEVCV3
	candidateEncodeH264V3
)

type candidateAudioV3 int

const (
	candidateAudioCopyV3 candidateAudioV3 = iota
	candidateAudioConvertV3
)

type candidateDeliveryV3 int

const (
	candidateOriginalHTTPV3 candidateDeliveryV3 = iota
	candidateProgressiveV3
	candidateHLSV3
)

// candidateSubtitleV3 is how an HLS stream carries the selected subtitle;
// other deliveries use their own subtitle decision.
type candidateSubtitleV3 int

const (
	candidateOnDemandRenditionsV3 candidateSubtitleV3 = iota
	candidatePipelineRenditionV3
	candidateSidecarV3
)

// candidatePreferenceV3 orders candidates; each rule breaks the ties the rules
// before it leave.
var candidatePreferenceV3 = []func(a, b candidateV3) int{
	// A surround bitstream remux, then the original file, then a copy remux,
	// then an encode.
	func(a, b candidateV3) int { return cmp.Compare(a.route, b.route) },
	// Dolby Vision conversions before the copy, the copy before the strip,
	// HEVC before H.264.
	func(a, b candidateV3) int { return cmp.Compare(a.video, b.video) },
	// Audio copied before converted.
	func(a, b candidateV3) int { return cmp.Compare(a.audio, b.audio) },
	// Progressive before HLS.
	func(a, b candidateV3) int { return cmp.Compare(a.delivery, b.delivery) },
	// On-demand renditions, then the pipeline rendition, then a sidecar.
	func(a, b candidateV3) int { return cmp.Compare(a.subtitle, b.subtitle) },
}

func sortCandidatesV3(candidates []candidateV3) {
	slices.SortStableFunc(candidates, func(a, b candidateV3) int {
		for _, rule := range candidatePreferenceV3 {
			if order := rule(a, b); order != 0 {
				return order
			}
		}
		return 0
	})
}

func audioOpV3(convert bool) candidateAudioV3 {
	if convert {
		return candidateAudioConvertV3
	}
	return candidateAudioCopyV3
}

type candidatePlannerV3 struct {
	input             PlannerInputV3
	file              *models.MediaFile
	source            SourceDescriptorV3
	capRequiresEncode bool
	// serverCapBinds is set when the server's stream bitrate limit, not the
	// request's own cap, is the one the request plans under.
	serverCapBinds bool
	video          videoFactsV3
	// hlsAACMissing is set when an HLS copy remux needed an AAC conversion no
	// HLS remux executor offers.
	hlsAACMissing string
	transcode     *transcodeSetupV3
	transcodeStop *PlannerResultV3
}

// PlanPlaybackV3 chooses a playable protocol-v3 route for one file from
// source and client facts.
func PlanPlaybackV3(input PlannerInputV3) PlannerResultV3 {
	if input.Now.IsZero() {
		input.Now = time.Now()
	}
	result := planPlaybackV3(input)
	if input.SkipOptionalCopies {
		return result
	}
	if single, ok := singleAudioInputV3(input, result); ok {
		if copied := planPlaybackV3(single); copied.Plan != nil && copied.PlayMethod == PlayRemux {
			copied.SingleAudioCopy = true
			input, result = single, copied
		}
	}
	if cacheable, ok := cacheableHLSCopyV3(input, result); ok {
		return cacheable
	}
	return result
}

// singleAudioInputV3 is the input that plans a copy of the video and the
// selected audio track, for a file whose bitrate the link forced into an
// encode. That bitrate counts every audio track because the original sends them
// all. A remux leaves the others out, so a file with dozens of tracks can fit
// that way with its picture unchanged. A track rate the probe did not find
// stays counted. Rates that leave under a quarter of the file are suspect, as
// when a re-encode kept old statistics tags, and the encode stands.
func singleAudioInputV3(input PlannerInputV3, planned PlannerResultV3) (PlannerInputV3, bool) {
	if planned.Plan == nil || planned.PlayMethod != PlayTranscode {
		return input, false
	}
	budgetKbps := StreamBudgetKbpsV3(optionalValueV3(input.Request.BandwidthEstimateKbps))
	file := cmp.Or(input.EffectiveFile, input.RequestedFile)
	fileKbps := normalizeBitrateKbpsV3(file.Bitrate)
	sentKbps := fileKbps
	played := playedAudioIndexV3(file, input.AudioTrackIndex)
	for index, track := range file.AudioTracks {
		if index != played {
			sentKbps -= max(track.Bitrate, 0)
		}
	}
	if fileKbps <= budgetKbps || sentKbps > budgetKbps || sentKbps < fileKbps/4 {
		return input, false
	}
	input.singleAudioKbps = sentKbps
	input.Request.BandwidthEstimateKbps = nil
	return input, true
}

// cacheableHLSCopyV3 is the HLS copy a client that keeps HLS segments
// (FeatureHLSClientCacheV3) plays instead of the original or progressive
// remux planned for it, whose bytes it cannot keep. The copy must present the
// same video, audio and subtitles: repackaging is worth a cache, a conversion
// the other route does without is not. One the attempt already tried is out of the running like any route,
// so a client that failed on it, or a server that cannot run it
// (PlannerResultV3.ClientCacheCopy), gets the original.
func cacheableHLSCopyV3(input PlannerInputV3, planned PlannerResultV3) (PlannerResultV3, bool) {
	if planned.Plan == nil || !HLSClientCacheV3(input.Request) ||
		planned.Plan.Delivery != DeliveryOriginalHTTPV3 && planned.Plan.Delivery != DeliveryRemuxProgressiveV3 {
		return PlannerResultV3{}, false
	}
	deliveries := maps.Clone(input.Request.ClientPlaybackContext.Deliveries)
	delete(deliveries, DeliveryClassOriginalHTTPV3)
	delete(deliveries, DeliveryClassProgressiveV3)
	input.Request.ClientPlaybackContext.Deliveries = deliveries
	hls := planPlaybackV3(input)
	if hls.Plan == nil || hls.Plan.Delivery != DeliveryRemuxHLSV3 ||
		!sameConversionsV3(hls, planned) || hls.SubtitleBurnIn != planned.SubtitleBurnIn ||
		hls.Plan.EffectiveRecipe.DynamicRange != planned.Plan.EffectiveRecipe.DynamicRange ||
		hls.Plan.EffectiveRecipe.AudioCodec != planned.Plan.EffectiveRecipe.AudioCodec {
		return PlannerResultV3{}, false
	}
	hls.ClientCacheCopy = true
	return hls, true
}

// sameConversionsV3 reports whether two routes convert the same things to the
// same formats, usually nothing.
func sameConversionsV3(a, b PlannerResultV3) bool {
	names := func(result PlannerResultV3) []string {
		var names []string
		for _, transformation := range result.Plan.Transformations {
			names = append(names, transformation.Name)
		}
		slices.Sort(names)
		return names
	}
	return a.TranscodeAudio == b.TranscodeAudio && slices.Equal(names(a), names(b)) &&
		(!a.TranscodeAudio || a.TargetAudioCodec == b.TargetAudioCodec &&
			a.TargetAudioChannels == b.TargetAudioChannels && a.TargetAudioBitrateKbps == b.TargetAudioBitrateKbps)
}

func planPlaybackV3(input PlannerInputV3) PlannerResultV3 {
	if input.RequestedFile == nil {
		return terminalPlannerResultV3("source_unavailable", "The requested media source is unavailable.", false)
	}
	file := input.EffectiveFile
	if file == nil {
		file = input.RequestedFile
	}
	if file.ProbeRejected() {
		return terminalPlannerResultV3(TerminalSourceUnreadableV3, TerminalSourceUnreadableMessageV3, false)
	}
	// No route plays an audio track FFmpeg cannot decode; another track can.
	if input.AudioTrackIndex >= 0 && input.AudioTrackIndex < len(file.AudioTracks) && !AudioTrackDecodable(file.AudioTracks, input.AudioTrackIndex, file.CodecAudio) {
		message := TerminalAudioTrackUndecodableMessageV3
		if !AnyAudioTrackDecodable(file.AudioTracks, file.CodecAudio) {
			message = TerminalNoDecodableAudioMessageV3
		}
		return terminalPlannerResultV3(TerminalAudioConversionUnsupportedV3, message, false)
	}
	p := &candidatePlannerV3{input: memoizeLookupsV3(input), file: file}
	p.source = SourceDescriptorFromFileV3(file, input.AudioTrackIndex)
	requestCapKbps := optionalValueV3(input.Request.BandwidthCapKbps)
	p.serverCapBinds = input.ServerBitrateCapKbps > 0 && (requestCapKbps == 0 || input.ServerBitrateCapKbps <= requestCapKbps)
	p.capRequiresEncode = applyServerBitrateCapV3(&p.input, file, p.source)
	var result PlannerResultV3
	if file.IsAudioOnly() {
		result = p.planAudioOnly()
	} else {
		result = p.planVideo()
	}
	// Under a cap the source must be encoded to fit, only encoding candidates
	// exist, so only a refusal changes: the cap names it.
	if p.capRequiresEncode && result.Terminal != nil {
		result = terminalPlannerResultV3(TerminalBitratePolicyUnavailableV3, "This stream exceeds the server bitrate limit, and no compliant transcoding route is available.", result.Terminal.Retryable)
	}
	if result.Plan != nil {
		result.Plan.ActiveQuality = activeQualityV3(p.input.Request, *result.Plan)
		markNativeSelectableV3(result.Plan, file, p.input)
	}
	return result
}

// memoizeLookupsV3 makes each lazy lookup run at most once per planning run;
// candidates that share an executor pool or a file probe ask it repeatedly.
func memoizeLookupsV3(input PlannerInputV3) PlannerInputV3 {
	input.ProgressiveRemuxRegistry = memoV3(input.ProgressiveRemuxRegistry)
	input.HLSRemuxRegistry = memoV3(input.HLSRemuxRegistry)
	input.HLSVideoRegistry = memoV3(input.HLSVideoRegistry)
	input.HLSRegistry = memoV3(input.HLSRegistry)
	input.HLSToneMapCapabilities = memoV3(input.HLSToneMapCapabilities)
	input.DVRPUStrippable = memoV3(input.DVRPUStrippable)
	input.SubtitleRenditionExecutable = memoV3(input.SubtitleRenditionExecutable)
	input.RemuxSubtitleRenditionExecutable = memoV3(input.RemuxSubtitleRenditionExecutable)
	input.OnDemandSubtitleRenditionsExecutable = memoV3(input.OnDemandSubtitleRenditionsExecutable)
	input.RemuxOnDemandSubtitleRenditionsExecutable = memoV3(input.RemuxOnDemandSubtitleRenditionsExecutable)
	input.CueIndexedSubtitleTracks = memoV3(input.CueIndexedSubtitleTracks)
	return input
}

func memoV3[T any](lookup func() T) func() T {
	if lookup == nil {
		return nil
	}
	return sync.OnceValue(lookup)
}

// selectCandidateV3 returns the first viable candidate not yet attempted.
// enter runs once per route, in order, before that route's first candidate or
// at the end for routes without one, and may end planning with a refusal.
// evaluate returns a candidate's result, nil when it is not viable, or a
// refusal that ends planning.
//
// A candidate that converts audio is passed over when the viewer's account
// may not convert audio, since admission would refuse it. When no later
// candidate plays, that is the refusal: the passed-over candidate would have
// played but for the account's audio permission.
func (p *candidatePlannerV3) selectCandidateV3(candidates []candidateV3, enter func(candidateRouteV3) *PlannerResultV3,
	evaluate func(candidateV3) (*PlannerResultV3, *PlannerResultV3), exhausted PlannerResultV3) PlannerResultV3 {
	output := p.input.Request.ClientPlaybackContext.Output.OutputContextID
	end := candidateTranscodeV3 + 1
	next := candidateSurroundBitstreamV3
	audioRefused := false
	refuse := func(refusal PlannerResultV3) PlannerResultV3 {
		if audioRefused {
			return terminalPlannerResultV3(TerminalAudioTranscodingDisabledV3, TerminalAudioTranscodingDisabledMessageV3, false)
		}
		return refusal
	}
	for _, candidate := range append(candidates, candidateV3{route: end}) {
		for ; next <= candidate.route && next < end; next++ {
			if stop := enter(next); stop != nil {
				return refuse(*stop)
			}
		}
		if candidate.route == end {
			break
		}
		result, stop := evaluate(candidate)
		if stop != nil {
			return refuse(*stop)
		}
		if result != nil && !planAttemptedV3(*result.Plan, output, p.input.AttemptedKeys) {
			if result.TranscodeAudio && p.input.Settings.ViewerAudioTranscodeDisabled {
				audioRefused = true
				continue
			}
			return *result
		}
	}
	return refuse(exhausted)
}

func refusalV3(result PlannerResultV3) *PlannerResultV3 { return &result }

func exhaustedV3() PlannerResultV3 {
	return terminalPlannerResultV3("adaptation_exhausted", "All compatible playback recipes have already failed for this output route.", false)
}

// newPlanV3 is the plan every route of this file starts from.
func (p *candidatePlannerV3) newPlanV3(subtitle SubtitlePolicyResultV3) PlanV3 {
	request := p.input.Request
	recipe := recipeFromSourceV3(p.source)
	if p.input.singleAudioKbps > 0 {
		// Clients step down from this rate when the stream stalls.
		recipe.BitrateKbps = &p.input.singleAudioKbps
	}
	return PlanV3{
		ProtocolVersion:        ProtocolV3,
		ExpiresAt:              NewPlanExpiryV3(p.input.Now),
		SelectedTracks:         selectedTracksForPlanV3(p.file, p.input.AudioTrackIndex, subtitle),
		EffectiveRecipe:        recipe,
		Transformations:        []TransformationV3{},
		AppliedQuirks:          []AppliedQuirkV3{},
		RuntimeCorrections:     []string{},
		DegradationWarnings:    []DegradationWarningV3{},
		RequestedMediaFileID:   p.input.RequestedFile.ID,
		EffectiveMediaFileID:   p.file.ID,
		Source:                 p.source,
		SubtitleFidelityPolicy: subtitlePolicyNameV3(request.SubtitleFidelityPreference),
		Timeline:               TimelineV3{SourceStartSeconds: floatOrZeroV3(request.StartPosition), PlayerStartSeconds: floatOrZeroV3(request.StartPosition), CanSeekAnywhere: true, SeekRestoration: "player_position"},
	}
}

func (p *candidatePlannerV3) finalizeV3(plan *PlanV3) {
	finalizePlanIdentityV3(plan, p.input.Request.PlaybackAttemptID, p.input.Request.ClientPlaybackContext.Output.OutputContextID)
}

func streamV3(protocol StreamProtocolV3, container, mime string) StreamV3 {
	return StreamV3{Protocol: protocol, Container: container, MIMEType: mime, Headers: map[string]string{}, HeaderRefresh: HeaderRefreshNoneV3}
}

// planAudioOnly plans a file without a video track: the original file, or a
// progressive remux whose one audio recipe the facts fix.
func (p *candidatePlannerV3) planAudioOnly() PlannerResultV3 {
	request, source := p.input.Request, p.source
	audioOK, _, audioClaims := audioEligibilityV3(source, request)
	capKbps := optionalValueV3(request.BandwidthCapKbps)
	capExceeded := capKbps > 0 && (source.BitrateKbps > capKbps || p.input.ServerBitrateCapKbps > 0 && source.BitrateKbps <= 0)
	if source.AudioCodec == "" {
		return terminalPlannerResultV3("source_metadata_incomplete", "The source is missing audio metadata required for a validated playback route.", true)
	}
	base := p.newPlanV3(SubtitlePolicyResultV3{SelectedIndex: -1, TransportIndex: -1})
	base.Claims = ValidationClaimsV3{Audio: audioClaims}
	base.Subtitle = SubtitleDecisionV3{Mode: SubtitleOffV3, Inventory: []SubtitleInventoryItemV3{}}
	base.AvailableQualities = audioAvailableQualitiesV3(source)
	remux := base
	remux.Delivery = DeliveryRemuxProgressiveV3
	remux.Stream = streamV3(StreamHTTPProgressiveV3, containerMP4V3, AudioOnlyRemuxMIMEV3)
	remux.DecisionReason = decisionReasonContainerNormalizationV3
	// The remux copies unless the copy cannot play there.
	forced := !audioOK || capExceeded
	convert := forced || !deliverySupportsPlanV3(request, DeliveryClassProgressiveV3, remux)
	candidates := []candidateV3{{route: candidateRemuxV3, delivery: candidateProgressiveV3, audio: audioOpV3(convert)}}
	if audioOK && !capExceeded && containsFoldV3(request.Capabilities.Containers, source.Container) &&
		originalPlaysAudioV3(p.file, p.source, p.input.AudioTrackIndex, request) {
		candidates = append(candidates, candidateV3{route: candidateOriginalV3})
	}
	sortCandidatesV3(candidates)
	enter := func(route candidateRouteV3) *PlannerResultV3 {
		if route == candidateRemuxV3 && !deliveryAvailableV3(request, DeliveryClassProgressiveV3) {
			return refusalV3(terminalPlannerResultV3("adaptation_unavailable", "No validated playback route is available for this audio source.", false))
		}
		return nil
	}
	evaluate := func(c candidateV3) (*PlannerResultV3, *PlannerResultV3) {
		if c.route == candidateRemuxV3 {
			return p.audioOnlyRemux(remux, convert, forced, capExceeded)
		}
		plan := base
		plan.Delivery = DeliveryOriginalHTTPV3
		plan.Stream = streamV3(StreamHTTPProgressiveV3, source.Container, MimeFromExtension(p.file.FilePath))
		plan.DecisionReason = decisionReasonValidatedOriginalV3
		p.finalizeV3(&plan)
		if !deliverySupportsPlanV3(request, DeliveryClassOriginalHTTPV3, plan) {
			return nil, nil
		}
		return &PlannerResultV3{Plan: &plan, PlayMethod: PlayDirect, SubtitleTrackIndex: -1, SubtitleTransportTrackIndex: -1}, nil
	}
	result := p.selectCandidateV3(candidates, enter, evaluate, exhaustedV3())
	result.AdaptationReasons = p.audioOnlyAdaptationReasonsV3(result, audioOK, capExceeded)
	return result
}

func (p *candidatePlannerV3) audioOnlyRemux(plan PlanV3, convert, forced, capExceeded bool) (*PlannerResultV3, *PlannerResultV3) {
	request, source := p.input.Request, p.source
	undecodable := refusalV3(terminalPlannerResultV3("adaptation_unavailable", "The progressive delivery cannot decode the planned audio recipe.", false))
	channels, bitrate := 0, 0
	if convert {
		registry := p.input.progressiveRemuxRegistry()
		aacOK := registry != nil && registry.Available(TransformationAudioToAACV3)
		channels = audioOnlyAACOutputChannelsV3(request, source)
		bitrate = audioOnlyAACBitrateKbpsV3(optionalValueV3(request.BandwidthCapKbps))
		capped := forced && p.input.ServerBitrateCapKbps > 0
		if capped {
			bitrate = min(bitrate, p.input.ServerBitrateCapKbps*95/100)
		}
		switch {
		case !aacOK && forced:
			return nil, refusalV3(terminalPlannerResultV3(TerminalAudioConversionUnsupportedV3, "The required validated AAC conversion toolchain is unavailable.", true))
		case !aacOK:
			return nil, undecodable
		case capped && bitrate < 32:
			return nil, refusalV3(terminalPlannerResultV3(TerminalBitratePolicyUnavailableV3, "The server bitrate limit is too low for a playable audio stream.", false))
		}
		applyAudioOnlyAACConversionV3(&plan, channels, bitrate, forced && capExceeded)
	}
	if !deliverySupportsPlanV3(request, DeliveryClassProgressiveV3, plan) {
		return nil, undecodable
	}
	p.finalizeV3(&plan)
	return &PlannerResultV3{Plan: &plan, PlayMethod: PlayRemux, TranscodeAudio: convert, TargetAudioCodec: plan.EffectiveRecipe.AudioCodec, SourceAudioChannels: stereoDownmixSourceChannelsV3(source.AudioChannels, channels, convert), TargetAudioChannels: channels, TargetAudioBitrateKbps: bitrate, SubtitleTrackIndex: -1, SubtitleTransportTrackIndex: -1}, nil
}
