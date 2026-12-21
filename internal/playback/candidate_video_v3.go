package playback

// Wire tokens a plan carries that tests also name.
const (
	decisionReasonValidatedOriginalV3 = "validated_original_playback"
	degradationDVRemovedV3            = "dolby_vision_removed"
	dvBaseLayerReasonV3               = "base_layer_compatible_hevc"
	degradationDVBaseLayerOnlyV3      = "dolby_vision_base_layer_only"
	transcodeReasonCopyExhaustedV3    = "copy_routes_exhausted"
	audioReasonNoTrackV3              = "no_audio_track"
)

// videoFactsV3 is what the planner knows about a video file before it builds
// any candidate: what each delivery can carry, and the plan every route
// starts from.
type videoFactsV3 struct {
	subtitle, remuxSubtitle, hlsSubtitle               SubtitlePolicyResultV3
	originalSubtitleOK, remuxSubtitleOK, hlsSubtitleOK bool
	quality                                            QualityResultV3
	videoOK                                            bool
	high10                                             *AppliedQuirkV3
	rangeOK, clientManagedRange, dv8BaseOK             bool
	dv8BaseRange                                       string
	audioOK, originalAudioOK, noAudioTrack             bool
	originalHEVCBlocker                                string
	softwarePreservesSource                            bool
	audioClaims                                        AudioClaimsV3
	stripProgressive, stripHLS                         bool
	stripDeferred                                      bool
	clientDV81, clientHDR10, serverDV81                bool
	base                                               PlanV3
	// mustAdapt rules out packaged video copies. The web player's original
	// can use a software decoder with its own resolution limit.
	mustAdapt, remuxActive, transcodeStage, subtitleForced bool
	// sourceFailsOnClient means a strict web decoder would fail this
	// copy-unsafe source both as is and copied, so neither is offered.
	sourceFailsOnClient bool
	// evidenceInsufficient means the client's evidence tier, not a known
	// decode gap, kept the video off copy routes.
	evidenceInsufficient bool
	transcodeReason      string
	remuxAudio           remuxAudioFactsV3
}

// remuxAudioFactsV3 is the one audio decision of each copy-remux delivery.
type remuxAudioFactsV3 struct {
	progressiveCodecConverts, progressiveChannelLimited, progressiveConverts bool
	hlsCodecConverts, hlsChannelLimited, hlsTranscode, hlsQuirkConverts      bool
	// hlsConverts includes the device quirk that converts audio HLS could copy.
	hlsConverts                            bool
	progressiveAACChannels, hlsAACChannels int
	firefoxAAC, hlsQuirk                   *AppliedQuirkV3
}

func (f *videoFactsV3) originalRangeOK() bool {
	return f.rangeOK || f.clientManagedRange || f.dv8BaseOK
}

func (f *videoFactsV3) anyCopyRange() bool {
	return f.originalRangeOK() || f.stripProgressive || f.stripHLS || f.serverDV81 || f.clientDV81 || f.clientHDR10
}

func (p *candidatePlannerV3) planVideo() PlannerResultV3 {
	if refusal := p.videoFacts(); refusal != nil {
		return *refusal
	}
	exhausted := terminalPlannerResultV3("adaptation_unavailable", "No validated playback route is available for this source and output route.", false)
	if p.video.transcodeStage {
		exhausted = exhaustedV3()
	}
	result := p.selectCandidateV3(p.videoCandidates(), p.enterVideoRoute, p.evaluateVideo, exhausted)
	result.AdaptationReasons = p.videoAdaptationReasonsV3(result)
	return result
}

// videoFacts fills p.video, or refuses when no candidate could exist. The
// lazy lookups it makes are the ones the facts themselves depend on.
func (p *candidatePlannerV3) videoFacts() *PlannerResultV3 {
	in, file, source, f := p.input, p.file, p.source, &p.video
	request := in.Request
	policy := func(class string) SubtitlePolicyResultV3 {
		return ResolveSubtitlePolicyV3(file, request, in.Settings.transcodes(), class, in.AdditionalSubtitles, in.AudioTrackIndex, in.SubtitleTrackFacts)
	}
	f.subtitle, f.remuxSubtitle, f.hlsSubtitle = policy(DeliveryClassOriginalHTTPV3), policy(DeliveryClassProgressiveV3), policy(DeliveryClassHLSV3)
	if f.subtitle.Terminal != nil && f.remuxSubtitle.Terminal != nil && f.hlsSubtitle.Terminal != nil {
		return &PlannerResultV3{Terminal: f.subtitle.Terminal, SubtitleTrackIndex: -1, SubtitleTransportTrackIndex: -1}
	}
	f.originalSubtitleOK = f.subtitle.Terminal == nil && !f.subtitle.RequiresBurn
	f.remuxSubtitleOK = f.remuxSubtitle.Terminal == nil && !f.remuxSubtitle.RequiresBurn
	f.hlsSubtitleOK = f.hlsSubtitle.Terminal == nil && !f.hlsSubtitle.RequiresBurn
	f.quality = ResolveQualityPolicyV3(request, source)
	if p.capRequiresEncode {
		// The quality resolver sizes from the video track rate, which can
		// undercount the total a source-preserving route sends.
		f.quality.RequiresTranscode, f.quality.PreservesSource = true, false
		capKbps := optionalValueV3(request.BandwidthCapKbps)
		if f.quality.BitrateKbps <= 0 {
			f.quality.BitrateKbps = capKbps
		} else {
			f.quality.BitrateKbps = min(f.quality.BitrateKbps, capKbps)
		}
	}
	videoOK, evidenceInsufficient := videoEligibleV3(source, request)
	if quirk, ok := high10DecodeOverrideV3(source, request); !videoOK && ok {
		videoOK, f.high10 = true, quirk
	}
	f.videoOK, f.evidenceInsufficient = videoOK, evidenceInsufficient
	rangeOK, videoClaims := outputRangeEligibleV3(source, request)
	f.rangeOK = rangeOK
	defaultAudio := audioSelectionUsesContainerDefaultV3(file, in.AudioTrackIndex)
	var softwareHeight int
	f.originalHEVCBlocker, softwareHeight = p.webHEVCOriginalSupport(defaultAudio)
	// max_resolution comes from native decoders. Only the original can use
	// software HEVC above that ceiling. Check Auto's budget at the higher
	// resolution without increasing the size of fallback HLS encodes.
	if softwareHeight > 0 && f.quality.RequiresTranscode && !f.quality.ExplicitRung && !p.capRequiresEncode {
		software := request
		software.Capabilities.MaxResolution = heightLabel(softwareHeight)
		f.softwarePreservesSource = ResolveQualityPolicyV3(software, source).PreservesSource
	}
	f.clientManagedRange = f.originalHEVCBlocker == "" && clientManagesOriginalDynamicRangeV3(source, request)
	f.dv8BaseOK, f.dv8BaseRange = clientDV8BaseLayerFallbackV3(source, request)
	audioOK, passthrough, audioClaims := audioEligibilityV3(source, request)
	f.originalAudioOK = defaultAudio || clientSelectsOriginalAudioTrackV3(request)
	// Video-only media has no audio to adapt.
	f.noAudioTrack = source.AudioCodec == "" && len(file.AudioTracks) == 0
	if !audioOK && f.noAudioTrack {
		audioOK, audioClaims.Reason = true, audioReasonNoTrackV3
	}
	f.audioOK, f.audioClaims = audioOK, audioClaims
	stripUnsupported := p.dolbyVisionFacts()
	// Name the real cause, a source whose Dolby Vision metadata cannot be
	// removed, when nothing else can play it and no tone-map encode can run.
	// With transcoding off, the transcode gate names the cause instead
	// (transcoding_disabled), and another version may still play.
	if stripUnsupported && in.Settings.transcodes() && !f.originalRangeOK() && !f.serverDV81 && !f.clientDV81 && !f.clientHDR10 &&
		(!resolveToneMapRecipeV3(in, source, nil).ok || !encodeCanRunV3(in, source)) {
		return refusalV3(terminalPlannerResultV3(TerminalDVConversionUnsupportedV3,
			"This source's Dolby Vision metadata cannot be removed cleanly, and this device cannot play the source as it is.", false))
	}
	p.videoBase(videoClaims, passthrough, stripUnsupported)
	if !routeVideoMetadataCompleteV3(source) {
		return refusalV3(terminalPlannerResultV3("source_metadata_incomplete", "The source is missing video metadata required for a validated playback route.", true))
	}
	if !videoOK && evidenceInsufficient {
		f.base.DegradationWarnings = append(f.base.DegradationWarnings, DegradationWarningV3{Code: EvidenceInsufficientForDirectV3, Message: "The client's capability evidence tier cannot validate this stream for a direct route; an adapted route is used instead."})
	}
	p.routeFacts(evidenceInsufficient)
	return nil
}

// The web player lists the union of two decoders on original_http. Outside
// the software decoder's limits the media element must play the file alone.
// Its container and audio lists are the native progressive probes. Neither
// an MSE claim nor an HDR-only sample entry proves native original support.
func (p *candidatePlannerV3) webHEVCOriginalSupport(defaultAudio bool) (blocker string, softwareHeight int) {
	source, request := p.source, p.input.Request
	if source.VideoCodec != transcodeCodecHEVC || !webPlaybackV3(request) {
		return "", 0
	}
	deliveries := request.ClientPlaybackContext.Deliveries
	claims := deliveries[DeliveryClassOriginalHTTPV3].ValidatedClaims
	var width, height int
	switch {
	case containsFoldV3(claims, "software_hevc_1080p30_v1"):
		width, height = 1920, 1080
	case containsFoldV3(claims, "software_hevc_2160p30_v1"):
		width, height = 3840, 2160
	default:
		return "", 0
	}
	// A legacy resolution label can supply estimated dimensions in source.
	// The software decoder needs the scan's actual width and height.
	tracks := p.file.VideoTracks
	softwareVideo := len(tracks) > 0 && tracks[0].Width > 0 && tracks[0].Height > 0 && softwareHEVCFitsV3(source, width, height)
	nativeOnlyAudio := source.AudioCodec != "" && containsFoldV3(claims, "native_only_audio_"+source.AudioCodec+"_v1")
	if softwareVideo && !nativeOnlyAudio {
		return "", height
	}
	native := deliveries[DeliveryClassProgressiveV3]
	switch {
	case !containsFoldV3(claims, "native_hevc_original_v1") || !containsFoldV3(native.VideoCodecs, source.VideoCodec):
		if softwareVideo {
			return AdaptationAudioCodecUnsupported, 0
		}
		return AdaptationVideoCodecUnsupported, 0
	case source.DynamicRange != DynamicRangeSDRV3:
		// Native HDR evidence applies to a packaged stream. A presenter
		// claim cannot raise the software decoder's limit.
		return AdaptationDynamicRangeUnsupported, 0
	case !native.Enabled || !native.SupportedOnDevice || !containsFoldV3(native.Containers, source.Container):
		return AdaptationContainerUnsupported, 0
	case !defaultAudio:
		return AdaptationAudioTrackSelection, 0
	case source.AudioCodec != "" && !containsFoldV3(native.AudioDecodeCodecs, source.AudioCodec):
		return AdaptationAudioCodecUnsupported, 0
	default:
		return "", 0
	}
}

// dolbyVisionFacts settles which Dolby Vision conversions are open. Each
// delivery asks its own executor pool, and the RPU probe runs only once one
// of them offers the strip. When the client can already play the original
// file's dynamic range, strip probing is deferred until a copy-remux route is
// actually entered so direct plays never pay for an FFmpeg bitstream probe.
// It reports a strip the source itself cannot take.
func (p *candidatePlannerV3) dolbyVisionFacts() bool {
	in, source, f := p.input, p.source, &p.video
	request := in.Request
	hlsOK := deliveryAvailableV3(request, DeliveryClassHLSV3)
	f.clientDV81 = canClientTransformDV7ToDV81V3(source, request)
	f.serverDV81 = hlsOK && canServerConvertDV7ToDV81V3(source, p.file, request, in.hlsRemuxRegistry)
	f.clientHDR10 = canClientTransformDV7ToHDR10V3(source, request)
	stripEligible := source.DynamicRange == DynamicRangeDolbyVisionV3 && clientSupportsHDR10V3(request, source) &&
		(source.DVProfile == 7 || source.DVProfile == 8 && source.DVBLCompatID == 1)
	if !stripEligible {
		return false
	}
	if f.originalRangeOK() || f.clientDV81 || f.clientHDR10 {
		f.stripDeferred = deliveryAvailableV3(request, DeliveryClassProgressiveV3) || hlsOK
		return false
	}
	return p.probeDVStripCapabilities()
}

func (p *candidatePlannerV3) probeDVStripCapabilities() bool {
	in, source, f := p.input, p.source, &p.video
	request := in.Request
	if deliveryAvailableV3(request, DeliveryClassProgressiveV3) {
		f.stripProgressive = canStripDolbyVisionToHDR10V3(source, request, in.progressiveRemuxRegistry())
	}
	if deliveryAvailableV3(request, DeliveryClassHLSV3) {
		f.stripHLS = canStripDolbyVisionToHDR10V3(source, request, in.hlsRemuxRegistry())
	}
	stripUnsupported := (f.stripProgressive || f.stripHLS) && !in.dvRPUStrippable()
	if stripUnsupported {
		f.stripProgressive, f.stripHLS = false, false
	}
	return stripUnsupported
}

func (p *candidatePlannerV3) resolveDeferredDVStrip() {
	f := &p.video
	if !f.stripDeferred {
		return
	}
	f.stripDeferred = false
	if !f.remuxActive {
		return
	}
	if p.probeDVStripCapabilities() {
		f.base.DegradationWarnings = append(f.base.DegradationWarnings, DegradationWarningV3{Code: "dolby_vision_strip_unsupported_by_source", Message: "This source's Dolby Vision metadata cannot be removed cleanly, so the validated HDR10 route is unavailable for it."})
	}
	remuxRangeOK := f.rangeOK && p.source.DVProfile != 7 || f.serverDV81
	f.remuxActive = !f.mustAdapt && !f.sourceFailsOnClient && (remuxRangeOK || f.stripProgressive || f.stripHLS) &&
		(f.remuxSubtitleOK || f.hlsSubtitleOK)
	if !f.remuxActive {
		anySubtitle := f.originalSubtitleOK || f.remuxSubtitleOK || f.hlsSubtitleOK
		p.transcodeStageFacts(f.evidenceInsufficient, anySubtitle)
	}
}

func (p *candidatePlannerV3) videoBase(videoClaims VideoClaimsV3, passthrough, stripUnsupported bool) {
	f := &p.video
	// Every delivery's policy addresses the same selected track.
	selected := f.subtitle
	for _, next := range []SubtitlePolicyResultV3{f.remuxSubtitle, f.hlsSubtitle} {
		if selected.Terminal != nil {
			selected = next
		}
	}
	base := p.newPlanV3(selected)
	base.Claims = ValidationClaimsV3{Video: videoClaims, Audio: f.audioClaims, Subtitles: f.subtitle.Claims}
	base.Claims.Audio.Passthrough = passthrough
	base.Subtitle = f.subtitle.Decision
	base.AvailableQualities = availableQualitiesV3(p.input, p.source)
	base.Subtitle.Inventory = BuildSubtitleInventoryV3(p.file, p.input.AdditionalSubtitles)
	if f.subtitle.Degraded {
		base.DegradationWarnings = append(base.DegradationWarnings, SubtitleTrackUnavailableWarningV3())
	}
	if p.source.DynamicRange == DynamicRangeHDRUnknownV3 && (f.rangeOK || f.clientManagedRange) {
		base.DegradationWarnings = append(base.DegradationWarnings, DegradationWarningV3{Code: "hdr_range_assumed_hdr10", Message: "The source is flagged HDR without precise range metadata; playback treats it as HDR10 unless the client resolves a more precise presentation."})
	}
	if stripUnsupported {
		base.DegradationWarnings = append(base.DegradationWarnings, DegradationWarningV3{Code: "dolby_vision_strip_unsupported_by_source", Message: "This source's Dolby Vision metadata cannot be removed cleanly, so the validated HDR10 route is unavailable for it."})
	}
	f.base = base
}

// routeFacts decides which routes get candidates. An automatic quality
// reduction from a bandwidth estimate or device limit that only an encode could
// deliver, when no encode can run and no lower version serves it, is dropped
// with a warning so the source plays. An explicit bandwidth cap is not dropped.
func (p *candidatePlannerV3) routeFacts(evidenceInsufficient bool) {
	in, source, f := p.input, p.source, &p.video
	anySubtitle := f.originalSubtitleOK || f.remuxSubtitleOK || f.hlsSubtitleOK
	// The lower version serves the 4K version's reductions, not its own: when
	// the lower version cannot be encoded either, its reduction is dropped
	// like any other version's.
	lowerVersionServes := is4KSourceV3(in.EffectiveFile, source) && lowerVersionServesQualitiesV3(in)
	if !f.softwarePreservesSource && in.ServerBitrateCapKbps == 0 && f.quality.RequiresTranscode && !f.quality.ExplicitRung && !f.quality.SourceExceedsCap && anySubtitle && f.videoOK &&
		f.anyCopyRange() && !encodeCanRunV3(in, source) && !lowerVersionServes {
		warnings := append(f.quality.Warnings, DegradationWarningV3{Code: "quality_reduction_unavailable", Message: "Reduced-quality transcoding is unavailable for this source; it is delivered at original quality."})
		f.quality = originalQualityResultV3(source)
		f.quality.Warnings = warnings
	}
	// A reduction that applies only to a fallback must not be reported
	// while playing the original. Attach it when entering the encode route.
	if !f.softwarePreservesSource {
		f.base.DegradationWarnings = append(f.base.DegradationWarnings, f.quality.Warnings...)
	}
	f.mustAdapt = f.quality.RequiresTranscode || !f.videoOK || !f.anyCopyRange() || !anySubtitle
	// A remux maps only the base layer, so Profile 7 is never copied as is.
	remuxRangeOK := f.rangeOK && source.DVProfile != 7 || f.serverDV81
	f.sourceFailsOnClient = source.VideoCopyUnsafe && strictParameterSetWebV3(in.Request)
	f.remuxActive = !f.mustAdapt && !f.sourceFailsOnClient && (remuxRangeOK || f.stripProgressive || f.stripHLS || f.stripDeferred) &&
		(f.remuxSubtitleOK || f.hlsSubtitleOK)
	if f.remuxActive {
		p.remuxAudioFacts()
	}
	p.transcodeStageFacts(evidenceInsufficient, anySubtitle)
}

// transcodeStageFacts decides whether encode candidates exist and the reason
// their plans name.
func (p *candidatePlannerV3) transcodeStageFacts(evidenceInsufficient, anySubtitle bool) {
	in, f := p.input, &p.video
	switch {
	case f.mustAdapt:
		f.transcodeStage = true
		if !f.quality.RequiresTranscode && !f.videoOK && evidenceInsufficient {
			f.transcodeReason = EvidenceInsufficientForDirectV3
		}
		// Only the burn-in forces the encode: a refusal names the subtitle.
		f.subtitleForced = !f.quality.RequiresTranscode && f.videoOK && f.anyCopyRange() && !anySubtitle
	case f.remuxActive && in.ServerBitrateCapKbps > 0 && (f.remuxAudio.progressiveConverts || f.remuxAudio.hlsConverts):
		// Special case: an audio-converting remux may not fit a server cap, so
		// the encode follows with its own reason, even without HLS.
		f.transcodeStage = true
	default:
		f.transcodeStage = deliveryAvailableV3(in.Request, DeliveryClassHLSV3)
		f.transcodeReason = transcodeReasonCopyExhaustedV3
	}
}

func (p *candidatePlannerV3) remuxAudioFacts() {
	request, source, f := p.input.Request, p.source, &p.video
	a := &f.remuxAudio
	a.progressiveChannelLimited = !f.noAudioTrack && deliveryExceedsMaxChannelsV3(request, DeliveryClassProgressiveV3, source.AudioCodec, source.AudioChannels)
	a.hlsChannelLimited = !f.noAudioTrack && deliveryExceedsMaxChannelsV3(request, DeliveryClassHLSV3, source.AudioCodec, source.AudioChannels)
	progressiveDecodes := deliverySupportsAudioClaimV3(request, DeliveryClassProgressiveV3, source.AudioCodec, f.audioClaims, f.audioOK)
	progressiveFitsMP4 := progressiveCopyFitsMP4V3(source.AudioCodec)
	progressiveCodecOK := f.noAudioTrack || progressiveFitsMP4 && progressiveDecodes
	hlsCodecOK := f.noAudioTrack || hlsNativeAudioCodecV3(source.AudioCodec) &&
		deliverySupportsAudioClaimV3(request, DeliveryClassHLSV3, source.AudioCodec, f.audioClaims, f.audioOK)
	// Matroska AAC timestamps break Firefox once copied into MP4, so both
	// remux deliveries re-encode it.
	a.firefoxAAC, _ = firefoxMatroskaAACTimingQuirkV3(source, request)
	a.progressiveCodecConverts = !progressiveCodecOK || a.firefoxAAC != nil
	a.progressiveConverts = a.progressiveCodecConverts || a.progressiveChannelLimited
	// A codec the client decodes but MP4 cannot carry keeps its surround, as
	// many channels as a ceiling allows.
	a.progressiveAACChannels = aacOutputChannelsV3(request, DeliveryClassProgressiveV3, source.AudioChannels,
		a.progressiveChannelLimited || progressiveDecodes && !progressiveFitsMP4)
	a.hlsCodecConverts = !hlsCodecOK || a.firefoxAAC != nil
	a.hlsTranscode = a.hlsCodecConverts || a.hlsChannelLimited
	a.hlsQuirk, _ = hlsEAC3AudioCorrectionV3(source, request)
	a.hlsQuirkConverts = a.hlsQuirk != nil && !a.hlsCodecConverts
	a.hlsConverts = a.hlsTranscode || a.hlsQuirk != nil
	switch {
	case a.hlsQuirkConverts:
		a.hlsAACChannels = aacOutputChannelsV3(request, DeliveryClassHLSV3, source.AudioChannels, false)
	case a.hlsTranscode:
		// Non-native codecs keep their surround, as many channels as a
		// ceiling allows.
		a.hlsAACChannels = aacOutputChannelsV3(request, DeliveryClassHLSV3, source.AudioChannels, a.hlsChannelLimited || !hlsNativeAudioCodecV3(source.AudioCodec))
	}
}

// The browser engine discards Dolby Vision metadata. Prefer a remux that
// keeps it, even when that takes an audio conversion. For HDR10, prefer
// native presentation on an HDR display only if both tracks are copied.
// Native HLS can also keep E-AC-3 object metadata on an SDR display.
func (p *candidatePlannerV3) preferNativeWebRemux(c candidateV3) bool {
	if c.route != candidateRemuxV3 {
		return false
	}
	if p.source.DynamicRange == DynamicRangeDolbyVisionV3 {
		return c.video != candidateServerStripV3
	}
	if c.audio != candidateAudioCopyV3 || !p.video.base.Claims.Video.HDR10 || p.source.VideoCodec != transcodeCodecHEVC {
		return false
	}
	class := DeliveryClassProgressiveV3
	if c.delivery == candidateHLSV3 {
		class = DeliveryClassHLSV3
	}
	req := p.input.Request
	delivery := req.ClientPlaybackContext.Deliveries[class]
	if !HasFeatureV3(delivery.Features, FeatureExplicitCodecListsV3) || delivery.HDRDetails == nil || !delivery.HDRDetails.HDR10 {
		return false
	}
	return req.Capabilities.HDR || c.delivery == candidateHLSV3 && p.source.AudioCodec == audioCodecEAC3 &&
		HasFeatureV3(delivery.Features, ClientNativeHLSPlaybackV3)
}

// videoCandidates lists every candidate the facts allow, then sorts them.
func (p *candidatePlannerV3) videoCandidates() []candidateV3 {
	f, source, request := &p.video, p.source, p.input.Request
	var candidates []candidateV3
	webManaged := f.clientManagedRange && webPlaybackV3(request)
	add := func(c candidateV3, ok bool, subtitles ...candidateSubtitleV3) {
		if webManaged && (c.video == candidateClientManagedV3 || p.preferNativeWebRemux(c)) {
			c.route = candidateWebHDRV3
		}
		for _, subtitle := range subtitles {
			if c.subtitle = subtitle; ok {
				candidates = append(candidates, c)
			}
		}
	}
	sidecar := []candidateSubtitleV3{candidateSidecarV3}
	hls := []candidateSubtitleV3{candidateOnDemandRenditionsV3, candidatePipelineRenditionV3, candidateSidecarV3}
	originalQuality := f.softwarePreservesSource || !f.mustAdapt && f.quality.PreservesSource
	if originalQuality && !f.sourceFailsOnClient && f.videoOK && f.audioOK && f.originalAudioOK && f.originalSubtitleOK && f.originalHEVCBlocker == "" &&
		containsFoldV3(request.Capabilities.Containers, source.Container) && deliveryAvailableV3(request, DeliveryClassOriginalHTTPV3) {
		original := func(video candidateVideoV3, ok bool) {
			add(candidateV3{route: candidateOriginalV3, video: video}, ok, sidecar...)
		}
		dv7 := source.DVProfile == 7
		// A dual-layer Profile 7 file plays original only when the client
		// converts or presents it itself.
		original(candidateClientDV81V3, dv7 && f.clientDV81)
		original(candidateClientHDR10V3, dv7 && f.clientHDR10)
		original(candidateCopyV3, !dv7 && f.rangeOK)
		original(candidateDV8BaseLayerV3, !dv7 && f.dv8BaseOK)
		// Even a native output can require client presentation when the
		// original delivery does not accept that range.
		original(candidateClientManagedV3, f.clientManagedRange && !f.dv8BaseOK)
	}
	add(candidateV3{route: candidateSurroundBitstreamV3, video: candidateCopyV3, audio: candidateAudioConvertV3, delivery: candidateHLSV3}, len(p.surroundBitstreamCodecs()) > 0, sidecar...)
	if f.remuxActive {
		strip := f.stripProgressive || f.stripHLS || f.stripDeferred
		a := &f.remuxAudio
		for video, ok := range map[candidateVideoV3]bool{
			candidateServerDV81V3:  f.serverDV81,
			candidateCopyV3:        source.DVProfile != 7 && (f.rangeOK || !strip),
			candidateServerStripV3: strip,
		} {
			// The server's Profile 8.1 conversion rewrites fMP4 HLS only.
			add(candidateV3{route: candidateRemuxV3, video: video, audio: audioOpV3(a.progressiveConverts), delivery: candidateProgressiveV3}, ok && video != candidateServerDV81V3, sidecar...)
			add(candidateV3{route: candidateRemuxV3, video: video, audio: audioOpV3(a.hlsConverts), delivery: candidateHLSV3}, ok, hls...)
		}
	}
	for _, video := range []candidateVideoV3{candidateEncodeHEVCV3, candidateEncodeH264V3} {
		add(candidateV3{route: candidateTranscodeV3, video: video, audio: candidateAudioConvertV3, delivery: candidateHLSV3}, f.transcodeStage, hls...)
	}
	sortCandidatesV3(candidates)
	return candidates
}

// enterVideoRoute holds the refusals that end planning between routes.
func (p *candidatePlannerV3) enterVideoRoute(route candidateRouteV3) *PlannerResultV3 {
	if route == candidateTranscodeV3 && p.video.softwarePreservesSource {
		p.video.base.DegradationWarnings = append(p.video.base.DegradationWarnings, p.video.quality.Warnings...)
	}
	if route == candidateRemuxV3 {
		p.resolveDeferredDVStrip()
	}
	a := &p.video.remuxAudio
	switch {
	case !p.video.remuxActive:
	case route == candidateRemuxV3:
		// Special case: when both remux deliveries must convert the codec and
		// neither pool offers AAC, the missing toolchain is the refusal, even
		// though an encode might run.
		if a.progressiveCodecConverts && a.hlsCodecConverts && !p.progressiveAACOK() &&
			(!deliveryAvailableV3(p.input.Request, DeliveryClassHLSV3) || !p.input.hlsRemuxRegistry().Available(TransformationAudioToAACV3)) {
			return refusalV3(terminalPlannerResultV3(TerminalAudioConversionUnsupportedV3, "The required validated AAC conversion toolchain is unavailable.", true))
		}
	case route == candidateTranscodeV3 && p.hlsAACMissing != "":
		// Special case: likewise when an HLS copy remux lacked only AAC.
		return refusalV3(terminalPlannerResultV3(TerminalAudioConversionUnsupportedV3, p.hlsAACMissing, true))
	}
	return nil
}

func (p *candidatePlannerV3) progressiveAACOK() bool {
	return p.video.remuxAudio.progressiveConverts && deliveryAvailableV3(p.input.Request, DeliveryClassProgressiveV3) &&
		p.input.progressiveRemuxRegistry().Available(TransformationAudioToAACV3)
}

func (p *candidatePlannerV3) evaluateVideo(c candidateV3) (*PlannerResultV3, *PlannerResultV3) {
	switch {
	case c.route == candidateSurroundBitstreamV3:
		return p.surroundBitstreamCandidate(), nil
	case c.route == candidateTranscodeV3:
		return p.transcodeCandidate(c)
	case c.delivery == candidateOriginalHTTPV3:
		return p.originalCandidate(c), nil
	case c.delivery == candidateHLSV3:
		return p.hlsRemuxCandidate(c), nil
	}
	return p.progressiveCandidate(c), nil
}
