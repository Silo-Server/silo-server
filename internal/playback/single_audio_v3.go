package playback

import "github.com/Silo-Server/silo-server/internal/models"

// The original file sends every audio track it holds. On a link that can carry
// its video but not all of that, automatic quality sends the video and the
// selected audio track instead, both copied: the picture and sound stay as they
// are, and only a change of audio track needs the server again.
const decisionReasonSingleAudioV3 = "single_audio_track"

// preferSingleAudio reports whether remux candidate c should come before the
// original file. It must cost the viewer nothing: neither stream is converted,
// and the selected subtitle is presented as the original would present it.
func (p *candidatePlannerV3) preferSingleAudio(c candidateV3) bool {
	f, request, source := &p.video, p.input.Request, p.source
	if c.route != candidateRemuxV3 || c.video != candidateCopyV3 || c.audio != candidateAudioCopyV3 || !f.rangeOK || p.input.SkipSingleAudio {
		return false
	}
	if quality, _ := NormalizeQualityV3(request.QualityPreference); quality != QualityAutoV3 {
		return false
	}
	budget := StreamBudgetKbpsV3(optionalValueV3(request.BandwidthEstimateKbps))
	if source.SentKbps() <= budget || source.RemuxKbps(false) > budget {
		return false
	}
	subtitle := f.remuxSubtitle
	if c.delivery == candidateHLSV3 {
		subtitle = f.hlsSubtitle
	}
	return subtitle.Claims == f.subtitle.Claims && subtitle.Decision.Mode == f.subtitle.Decision.Mode
}

// singleAudioAttempted reports whether c is a single-audio remux the client has
// already tried.
func (p *candidatePlannerV3) singleAudioAttempted(c candidateV3) bool {
	if c.route != candidateSingleAudioV3 || len(p.input.AttemptedKeys) == 0 {
		return false
	}
	result, _ := p.evaluateVideo(c)
	return result != nil && planAttemptedV3(*result.Plan, p.input.Request.ClientPlaybackContext.Output.OutputContextID, p.input.AttemptedKeys)
}

// singleAudioKbpsV3 is file's rate with only the audio track at audioIndex: the
// video's rate and that track's when both are known, else the whole file less
// the other tracks whose rates are known. It is 0 when the file's rate is
// unknown.
func singleAudioKbpsV3(source SourceDescriptorV3, file *models.MediaFile, audioIndex int) int {
	total := source.fileBitrateKbps
	if total <= 0 || audioIndex < 0 || audioIndex >= len(file.AudioTracks) || len(file.VideoTracks) == 0 {
		return total
	}
	selected := file.AudioTracks[audioIndex].Bitrate
	if file.VideoTracks[0].Bitrate > 0 && selected > 0 {
		return min(source.BitrateKbps+selected, total)
	}
	rest := total
	for i, track := range file.AudioTracks {
		if i != audioIndex {
			rest -= max(track.Bitrate, 0)
		}
	}
	return max(rest, source.BitrateKbps)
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
