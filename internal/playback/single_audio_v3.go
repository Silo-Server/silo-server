package playback

import "github.com/Silo-Server/silo-server/internal/models"

// The original file sends every audio track it holds. On a link that can carry
// its video but not all of that, automatic quality sends the video and the
// selected audio track instead, both copied: the picture and sound stay as they
// are, and only a change of audio track needs the server again.
const decisionReasonSingleAudioV3 = "single_audio_track"

// preferSingleAudio ranks the remuxes that copy the video and the selected audio
// track ahead of the original file when automatic quality keeps the picture but
// the link cannot carry the whole file. It must cost the viewer nothing: the
// original must be playable as it is, without a client's own HDR or Dolby Vision
// handling, neither stream is converted, and the selected subtitle is presented
// as the original would present it.
//
// Once the client has tried one of them, they keep a remux's usual rank, so the
// original comes next rather than another packaging of the same streams.
func (p *candidatePlannerV3) preferSingleAudio(candidates []candidateV3) {
	budget := StreamBudgetKbpsV3(optionalValueV3(p.input.Request.BandwidthEstimateKbps))
	quality, _ := NormalizeQualityV3(p.input.Request.QualityPreference)
	if p.input.SkipSingleAudio || quality != QualityAutoV3 || len(p.file.AudioTracks) < 2 || budget <= 0 || p.source.SentKbps() <= budget {
		return
	}
	originalPlays := false
	var remuxes []int
	for i, c := range candidates {
		switch {
		case c.route == candidateOriginalV3 && c.video == candidateCopyV3:
			result := p.originalCandidate(c)
			originalPlays = result != nil && !p.attempted(result)
		case c.route == candidateRemuxV3 && p.keepsOriginalPresentation(c):
			if p.clientTried(c) {
				return
			}
			remuxes = append(remuxes, i)
		}
	}
	if !originalPlays {
		return
	}
	for _, i := range remuxes {
		candidates[i].route = candidateSingleAudioV3
	}
}

// clientTried reports whether the client already tried candidate c, as opposed
// to the server having ruled it out for lack of an executor.
func (p *candidatePlannerV3) clientTried(c candidateV3) bool {
	if len(p.input.AttemptedKeys) == 0 {
		return false
	}
	result, _ := p.evaluateVideo(c)
	return result != nil && p.attempted(result) &&
		!planAttemptedV3(*result.Plan, p.input.Request.ClientPlaybackContext.Output.OutputContextID, p.input.UnroutableKeys)
}

// keepsOriginalPresentation reports whether remux c copies both streams and
// presents the selected subtitle as the original file does.
func (p *candidatePlannerV3) keepsOriginalPresentation(c candidateV3) bool {
	original, subtitle := &p.video.subtitle, &p.video.remuxSubtitle
	if c.delivery == candidateHLSV3 {
		subtitle = &p.video.hlsSubtitle
	}
	return c.video == candidateCopyV3 && c.audio == candidateAudioCopyV3 &&
		subtitle.Claims == original.Claims && subtitle.Decision.Mode == original.Decision.Mode
}

// singleAudioKbpsV3 is file's rate with only the audio track at audioIndex: the
// whole file less the other tracks, or the video's rate and that track's when
// another track's rate is unknown. It is 0 when the file's rate is unknown.
func singleAudioKbpsV3(source SourceDescriptorV3, file *models.MediaFile, audioIndex int) int {
	total := source.fileBitrateKbps
	if total <= 0 || audioIndex < 0 || audioIndex >= len(file.AudioTracks) || len(file.VideoTracks) == 0 {
		return total
	}
	rest, othersKnown := total, true
	for i, track := range file.AudioTracks {
		if i != audioIndex {
			rest -= max(track.Bitrate, 0)
			othersKnown = othersKnown && track.Bitrate > 0
		}
	}
	selected := file.AudioTracks[audioIndex].Bitrate
	tagged := min(source.BitrateKbps+max(selected, 0), total)
	if !othersKnown && file.VideoTracks[0].Bitrate > 0 && selected > 0 {
		return tagged
	}
	return max(rest, tagged)
}

// RemuxKbps is the rate of a remux that copies the video: with the selected
// audio track copied too, or at most the whole file's when that is converted.
func (s SourceDescriptorV3) RemuxKbps(convertsAudio bool) int {
	if convertsAudio || s.singleAudioKbps <= 0 {
		return s.SentKbps()
	}
	return s.singleAudioKbps
}

// IsOptionalRemuxV3 reports whether plan is a remux chosen over an original
// file the client can also play, which a caller may drop in its favor when
// admission or route preparation refuses the remux.
func IsOptionalRemuxV3(plan *PlanV3) bool {
	return IsSurroundBitstreamConversionV3(plan) || plan != nil && plan.DecisionReason == decisionReasonSingleAudioV3
}
