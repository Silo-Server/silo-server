package intromarkers

import (
	"math"

	"github.com/Silo-Server/silo-server/internal/mediasample"
)

// Combining audio and video credits evidence.
const (
	// creditsRefineMinimumSeconds keeps a run starting with the audio match
	// from counting as a later start.
	creditsRefineMinimumSeconds = 0.5
	// creditsRefineMinAudioOverlapSeconds requires a text run that moves an
	// audio start forward to still overlap at least this much non-silent audio
	// before audio.End, so a trailing silent scroll merged onto the end of a
	// credits theme never discards the theme before it.
	creditsRefineMinAudioOverlapSeconds = 5.0
	// creditsVideoBlackLeadSeconds bounds moving a start back over true
	// black before the first text.
	creditsVideoBlackLeadSeconds = 10.0
	// creditsAudioVideoBonus raises a strong audio match that video
	// corroborated, up to creditsAudioVideoMaximumConfidence.
	creditsAudioVideoBonus             = 0.05
	creditsAudioVideoMaximumConfidence = 0.95
	// creditsWeakAudioConfidence rates a match only one partner episode
	// confirmed, which counts only when a text run overlaps it.
	creditsWeakAudioConfidence = 0.65
	// creditsSeasonAudioSeconds is the shortest season-consistent match that
	// places credits ending before EOF without a text run (creditsAudio.seasonCredits).
	creditsSeasonAudioSeconds = 45.0
	// Video-only credits rate by how much of their text is on black: text
	// on light cards is more often a title card inside the story.
	creditsVideoLetteredConfidence = 0.60
	creditsVideoCardConfidence     = 0.55

	// Post-credits end protection bounds.
	creditsTrailingStorySeconds        = 8.0
	creditsEOFSilenceMinSeconds        = 0.8
	creditsEOFSilenceMinTailSeconds    = 3.5
	creditsEOFSilenceMinAudioAfterSecs = 3.0

	// mostlyStoryBetween thresholds for long stretches (>10 keyframes).
	mostlyStoryShortSpanKeyframes = 10
	mostlyStoryMinShare           = 0.85
	mostlyStoryMaxTextShare       = 0.10
)

// creditsAudio is a file's season audio match in the tail, before it is
// combined with video.
type creditsAudio struct {
	Start, End float64
	// Confirmations is how many partner episodes agreed with the match.
	Confirmations int
	// Confidence rates a strong match; zero means the match cannot stand on
	// its own.
	Confidence float64
}

// strong reports whether the match may place credits without video.
func (a creditsAudio) strong() bool {
	return a.Confirmations >= creditsMinimumConfirmations && a.Confidence > 0
}

// seasonCredits reports whether the match stands without video even when it
// stops before the end of the file: strong, season-consistent, and at least
// creditsSeasonAudioSeconds (credits over picture followed by a scene/preview).
func (a creditsAudio) seasonCredits() bool {
	return a.strong() && a.Confidence == creditsAudioConsistentConfidence && a.End-a.Start >= creditsSeasonAudioSeconds
}

// weak reports whether the match counts only with a text run over it.
func (a creditsAudio) weak() bool {
	return a.Confirmations == 1
}

// creditsAudioFor rates a file's season match. A match confirmed by at least
// two partner episodes is strong unless it is short and the season does not
// share its duration; a match one partner confirmed is weak.
func creditsAudioFor(match seasonMatch, profile matchProfile) creditsAudio {
	audio := creditsAudio{Start: match.Segment.Start, End: match.Segment.End, Confirmations: match.Confirmations}
	short := match.Segment.End-match.Segment.Start < profile.ShortSeconds
	switch {
	case match.Confirmations < creditsMinimumConfirmations || (short && !match.SeasonConsistent):
	case match.SeasonConsistent:
		audio.Confidence = profile.ConsistentConfidence
	default:
		audio.Confidence = profile.InconsistentConfidence
	}
	return audio
}

// creditsEvidence is what credits detection knows about one file's tail.
type creditsEvidence struct {
	// Audio is the file's season audio match, if any.
	Audio *creditsAudio
	// Keyframes are the tail's classified keyframes, empty without video.
	Keyframes []creditsKeyframe
	// Silences are the tail's silences in absolute media seconds.
	Silences []mediasample.Interval
}

// combineCredits places a file's credits from its tail evidence and checks
// them with applyCreditsGuards. Chapter credits are placed before this and
// win over everything here.
//
//   - A strong audio match grows over text runs that overlap it or lie
//     within creditsMergeGapSeconds, and its start moves to the first such
//     run, or to the true black just before it, when it still overlaps
//     non-silent audio and story keyframes lie between (credits-audio:video:v2).
//   - A qualifying text run reaching the end of the file that starts more
//     than creditsMergeGapSeconds after an audio match which does not reach
//     it wins: that match is most likely a recurring cue.
//   - A weak audio match counts only with a text run near it, and an audio
//     match no run corroborates must reach the end of the file unless the
//     season agrees on it and it lasts creditsSeasonAudioSeconds.
//   - Without usable audio, the last cluster of runs is the credits
//     (credits-video:v2) when it ends within limits.videoEOFSeconds (or
//     limits.videoStrongEOFSeconds for a strong lettered roll). Its start
//     moves back over the true black just before it, then to the end of a
//     silence between the story and the credits.
//   - For episodes, an end near EOF stays off EOF when trailing story follows
//     the credits' last text (endBeforeTrailingStory) or when a crisp interior
//     silence separates the credits from a post-credits preview or stinger
//     (trimEOFInteriorSilence).
func combineCredits(candidate Candidate, evidence creditsEvidence, limits creditsLimits) (Segment, bool) {
	duration := candidate.DurationSeconds
	keyframes := evidence.Keyframes
	runs := buildRuns(keyframes, limits.episode)
	segment, lastVideoEnd, ok := combineAudio(evidence.Audio, keyframes, evidence.Silences, &runs, duration)
	if !ok {
		segment, ok = placeVideoCredits(runs, keyframes, evidence.Silences, limits.WindowStart(duration), duration, limits)
		lastVideoEnd = segment.End
	}
	if !ok {
		return Segment{}, false
	}
	if limits.episode {
		segment.End = episodeCreditsEnd(segment, keyframes, evidence.Silences, lastVideoEnd, duration)
	} else {
		segment.End = snapCreditsEnd(segment.End, duration)
	}
	return applyCreditsGuards(segment, candidate, limits)
}

// episodeCreditsEnd returns where an episode's credits end. An end the EOF
// snap leaves at the end of the file moves back to a silence that separates
// the credits from a preview or stinger (trimEOFInteriorSilence), looked for
// after lastVideoEnd and no sooner than creditsMinimumSeconds into the
// credits.
func episodeCreditsEnd(segment Segment, keyframes []creditsKeyframe, silences []mediasample.Interval, lastVideoEnd, duration float64) float64 {
	end := endBeforeTrailingStory(segment, keyframes, duration)
	if end != duration {
		return end
	}
	from := math.Max(segment.Start+creditsMinimumSeconds, lastVideoEnd)
	return trimEOFInteriorSilence(from, end, duration, silences)
}

// combineAudio places credits from an audio match and the runs near it, and
// returns where the last of those runs ends (zero without one). When a later
// run reaching the end of the file overrides the match, it narrows runs to
// the runs after the match for the video-only path.
func combineAudio(audio *creditsAudio, keyframes []creditsKeyframe, silences []mediasample.Interval, runs *[]creditsRun, duration float64) (Segment, float64, bool) {
	if audio == nil || (!audio.strong() && !audio.weak()) {
		return Segment{}, 0, false
	}
	var near []creditsRun
	for _, run := range *runs {
		if run.End >= audio.Start-creditsMergeGapSeconds && run.Start <= audio.End+creditsMergeGapSeconds {
			near = append(near, run)
		}
	}
	if audio.weak() && len(near) == 0 {
		return Segment{}, 0, false
	}
	start, end, lastVideoEnd := growOverRuns(*audio, near, keyframes, silences)
	refined := start != audio.Start || end != audio.End

	var later []creditsRun
	for _, run := range *runs {
		if run.Start > end+creditsMergeGapSeconds {
			later = append(later, run)
		}
	}
	if len(later) > 0 && reachesEOF(later[len(later)-1].End, duration) && !reachesEOF(end, duration) {
		*runs = later
		return Segment{}, 0, false
	}
	if len(near) == 0 && !reachesEOF(end, duration) && !audio.seasonCredits() {
		return Segment{}, 0, false
	}

	segment := Segment{Start: start, End: end, Algorithm: CreditsAudioAlgorithm}
	switch {
	case audio.strong() && refined:
		segment.Confidence = math.Min(creditsAudioVideoMaximumConfidence, audio.Confidence+creditsAudioVideoBonus)
	case audio.strong():
		segment.Confidence = audio.Confidence
	default:
		segment.Confidence = creditsWeakAudioConfidence
	}
	if refined {
		segment.Algorithm = CreditsAudioVideoAlgorithm
	}
	return segment, lastVideoEnd, true
}

// growOverRuns grows an audio match over the text runs near it and returns
// the start, the end, and where the last of those runs ends (zero without
// one). The start moves to the first run, or to the true black just before
// it, when the match still overlaps creditsRefineMinAudioOverlapSeconds of
// non-silent audio from there and story keyframes lie between.
func growOverRuns(audio creditsAudio, near []creditsRun, keyframes []creditsKeyframe, silences []mediasample.Interval) (start, end, lastVideoEnd float64) {
	start, end = audio.Start, audio.End
	if len(near) == 0 {
		return start, end, 0
	}
	first := near[0]
	for _, run := range near {
		start = math.Min(start, run.Start)
		end = math.Max(end, run.End)
		lastVideoEnd = math.Max(lastVideoEnd, run.End)
		if run.Start < first.Start {
			first = run
		}
	}
	lead := blackLeadIn(keyframes, first)
	overlap := audio.End - lead
	if len(silences) > 0 && overlap > 0 {
		overlap = nonSilentDuration(lead, audio.End, silences)
	}
	if lead >= audio.Start+creditsRefineMinimumSeconds &&
		overlap >= creditsRefineMinAudioOverlapSeconds &&
		mostlyStoryBetween(keyframes, audio.Start, lead) {
		start = lead
	}
	return start, end, lastVideoEnd
}

// blackLeadIn returns where run's credits begin: the first of the true-black
// keyframes directly before its first text, when they all lie within
// creditsVideoBlackLeadSeconds of it, or else the run's start.
func blackLeadIn(keyframes []creditsKeyframe, run creditsRun) float64 {
	lead := run.Start
	for i := run.First - 1; i >= 0 && keyframes[i].Class == keyframeBlack; i-- {
		if run.Start-keyframes[i].Seconds > creditsVideoBlackLeadSeconds {
			return run.Start
		}
		lead = keyframes[i].Seconds
	}
	return lead
}

// mostlyStoryBetween reports whether keyframes in [from, to) show story rather
// than credits. When no keyframe lands strictly inside [from, to), it checks
// whether the last keyframe before from was story or mostly black. Over short
// spans every keyframe must be story or mostly black; over longer spans (>10
// keyframes) isolated scene fades or non-run text frames are tolerated as long
// as at least 85% are story/mostly-black and at most 10% are text.
func mostlyStoryBetween(keyframes []creditsKeyframe, from, to float64) bool {
	total, story, text, lastBefore := 0, 0, 0, -1
	for i, kf := range keyframes {
		if kf.Seconds < from {
			lastBefore = i
			continue
		}
		if kf.Seconds >= to {
			break
		}
		total++
		switch kf.Class {
		case keyframeContent, keyframeMostlyBlack:
			story++
		default:
			if kf.Class.text() {
				text++
			}
		}
	}
	if total == 0 {
		return lastBefore >= 0 && (keyframes[lastBefore].Class == keyframeContent || keyframes[lastBefore].Class == keyframeMostlyBlack)
	}
	if total <= mostlyStoryShortSpanKeyframes {
		return story == total
	}
	return float64(story)/float64(total) >= mostlyStoryMinShare && float64(text)/float64(total) <= mostlyStoryMaxTextShare
}

// endBeforeTrailingStory applies the EOF snap unless story follows the
// credits' last text to the end of the file (ignoring trailing black frames
// at EOF) for at least creditsTrailingStorySeconds and at most the snap
// distance: then the credits end at the first keyframe of that story.
func endBeforeTrailingStory(segment Segment, keyframes []creditsKeyframe, duration float64) float64 {
	end := snapCreditsEnd(segment.End, duration)
	if end < duration {
		return end
	}
	last := -1
	for i, k := range keyframes {
		if k.Seconds > segment.End+1 {
			break
		}
		if k.Class.text() {
			last = i
		}
	}
	if last < 0 || segment.End-keyframes[last].Seconds > creditsMergeGapSeconds {
		return end
	}
	after := keyframes[last+1:]
	for len(after) > 0 && after[len(after)-1].Class == keyframeBlack {
		after = after[:len(after)-1]
	}
	if len(after) < 2 {
		return end
	}
	for _, k := range after {
		if k.Class != keyframeContent {
			return end
		}
	}
	story := duration - after[0].Seconds
	if story < creditsTrailingStorySeconds || story > creditsEOFSnapSeconds || after[0].Seconds <= segment.Start {
		return end
	}
	return after[0].Seconds
}

// trimEOFInteriorSilence checks for a crisp silence (>= 0.8 s) starting at or
// after minStart and within creditsEOFSnapSeconds of EOF, followed by at least
// 3.5 s remaining and 3.0 s of non-silent audio (a post-credits preview or
// stinger separated from the credits by silence).
func trimEOFInteriorSilence(minStart, end, duration float64, silences []mediasample.Interval) float64 {
	if duration <= 0 {
		return end
	}
	for _, s := range silences {
		if s.End <= 0 || s.Start < minStart {
			continue
		}
		if s.End-s.Start >= creditsEOFSilenceMinSeconds &&
			duration-s.End >= creditsEOFSilenceMinTailSeconds &&
			duration-s.Start <= creditsEOFSnapSeconds &&
			nonSilentDuration(s.End, duration, silences) >= creditsEOFSilenceMinAudioAfterSecs {
			return s.Start
		}
	}
	return end
}

// placeVideoCredits places credits from text runs alone: the last cluster of
// runs, which must end within limits.videoEOFSeconds (or
// limits.videoStrongEOFSeconds for a strong lettered roll).
func placeVideoCredits(runs []creditsRun, keyframes []creditsKeyframe, silences []mediasample.Interval, windowStart, duration float64, limits creditsLimits) (Segment, bool) {
	clusters := clusterRuns(runs, limits.episode)
	if len(clusters) == 0 {
		return Segment{}, false
	}
	cluster := clusters[len(clusters)-1]
	maxEOF := limits.videoEOFSeconds
	if cluster.strongLettered() && limits.videoStrongEOFSeconds > maxEOF {
		maxEOF = limits.videoStrongEOFSeconds
	}
	if duration-cluster.End > maxEOF {
		return Segment{}, false
	}
	start := cluster.Start
	i := cluster.First - 1
	for ; i >= 0 && keyframes[i].Class == keyframeBlack && start-keyframes[i].Seconds <= creditsVideoBlackLeadSeconds; i-- {
		start = keyframes[i].Seconds
	}
	// A silence entirely between the last keyframe before the credits and
	// their start marks the cut; one reaching into either side does not.
	previous := windowStart
	if i >= 0 {
		previous = keyframes[i].Seconds
	}
	for _, silence := range silences {
		if silence.End > 0 && previous <= silence.Start && silence.End <= start && silence.End > previous {
			start = silence.End
		}
	}
	confidence := creditsVideoCardConfidence
	if 2*cluster.Lettered >= cluster.Text {
		confidence = creditsVideoLetteredConfidence
	}
	return Segment{Start: start, End: cluster.End, Confidence: confidence, Algorithm: CreditsVideoAlgorithm}, true
}
