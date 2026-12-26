package intromarkers

import (
	"encoding/hex"
	"math"
	"slices"
	"strconv"

	"github.com/Silo-Server/silo-server/internal/markers"
	"github.com/Silo-Server/silo-server/internal/models"
)

// Some files omit a leading logo and recap but keep the chapter times
// from the longer cut. The prefix gives us a second place to check. It
// doesn't tell us which cut this is.
type recapChapter struct {
	chapter  Segment
	prefix   float64
	borrowed bool
}

func recapIntro(c Candidate, openingNamed bool) recapChapter {
	prefix := markers.LeadingRecapEnd(c.Chapters, c.DurationSeconds)
	if prefix > 0 {
		if chapter, ok := DetectChapterIntro(c.Chapters, openingNamed); ok && chapter.Start >= prefix {
			return recapChapter{chapter: chapter, prefix: prefix}
		}
	}
	return recapChapter{}
}

// When a provider reported the displaced chapter of a different version,
// also check the audio of the copy without named chapters. The other
// version's bounds never place a marker on this file.
func recapChapters(files []Candidate, openingNamed bool) map[int]recapChapter {
	byFile := make(map[int]recapChapter)
	byEpisode := make(map[string][]*Candidate)
	for i := range files {
		c := &files[i]
		if r := recapIntro(*c, openingNamed); r.prefix > 0 {
			byFile[c.FileID] = r
			byEpisode[c.EpisodeID] = append(byEpisode[c.EpisodeID], c)
		}
	}
	if len(byFile) == 0 {
		return nil
	}
	for _, c := range files {
		if byFile[c.FileID].prefix > 0 || len(byEpisode[c.EpisodeID]) == 0 || !c.marker(kindIntro).present() {
			continue
		}
		if !c.providerIntro() && !c.holdsRecapCorrection() {
			continue
		}
		if _, ok := DetectChapterIntro(c.Chapters, openingNamed); ok {
			continue
		}
		for _, version := range byEpisode[c.EpisodeID] {
			r := byFile[version.FileID]
			if compatibleEpisodeVersionDuration(*version, c) && (c.holdsRecapCorrection() || c.marker(kindIntro).startsAt(r.chapter)) {
				r.borrowed = true
				byFile[c.FileID] = r
				break
			}
		}
	}
	return byFile
}

// A shift can include a different studio bumper. Require both edges of
// the shared audio to agree with the shift and with the chapter length.
func (r recapChapter) displacedBy(start, end float64) bool {
	return start < r.chapter.Start && displacedChapter(r.chapter, Segment{Start: start, End: end}) &&
		math.Abs(r.chapter.Start-r.prefix-start) <= 10 && math.Abs(r.chapter.End-r.prefix-end) <= 10
}

// Use the file's precise chapter edges only when both are near the music.
func (r recapChapter) correct(audio Segment) (Segment, bool) {
	if audio.Confidence < chromaprintInconsistentConfidence || !r.displacedBy(audio.Start, audio.End) {
		return Segment{}, false
	}
	start, end := r.chapter.Start-r.prefix, r.chapter.End-r.prefix
	distance := math.Max(math.Abs(start-audio.Start), math.Abs(end-audio.End))
	if !r.borrowed && distance <= anchorChapterSnapSeconds {
		audio.Start, audio.End = start, end
	}
	audio.Algorithm = ChromaprintRecapAlgorithm
	return audio, true
}

// Ignore suspect chapters during alignment so they cannot move a match
// or place another file's intro. The writer still needs the original
// chapter evidence to detect a concurrent probe.
//
// needSilences are the files whose chapter or correction this comparison
// cannot settle, because fingerprints were cached without silences. Their
// stored intro stays until readMissingSilences has read the openings again.
func (g candidateGroup) seasonIntros(inputs, manualInputs []fingerprintInput, cfg Config, complete bool) (segments map[int]Segment, needSilences []int) {
	hidden := make(map[int][]models.MediaChapter)
	for i := range inputs {
		if inputs[i].Candidate.recap.prefix > 0 {
			hidden[i] = inputs[i].Candidate.Chapters
			inputs[i].Candidate.Chapters = nil
		}
	}
	segments = CompareFingerprints(inputs, cfg)
	profile := introProfile(cfg)
	anchors := append(chapterIntroAnchors(inputs, g.OpeningNamed, segments), manualIntroAnchors(manualInputs, profile)...)
	placed := transferAnchorIntros(inputs, anchors, profile)
	for i, chapters := range hidden {
		inputs[i].Candidate.Chapters = chapters
	}
	silencesMissing := slices.ContainsFunc(inputs, func(input fingerprintInput) bool { return !input.SilencesRead })
	mixed := silencesMissing && slices.ContainsFunc(inputs, func(input fingerprintInput) bool { return input.SilencesRead })
	for _, input := range inputs {
		id, recap := input.Candidate.FileID, input.Candidate.recap
		if recap.prefix != 0 {
			if corrected, ok := recap.correct(segments[id]); ok {
				segments[id] = corrected
			} else if corrected, ok := recap.correct(placed[id]); ok {
				segments[id] = corrected
			}
			continue
		}
		// An anchor can repeat the displaced timing. Only a strong
		// direct match can establish or revise a correction.
		direct := segments[id]
		corrects := complete && input.canCorrectChapter(direct, g.OpeningNamed)
		restored, restores := input.confirmedChapter(direct, g.OpeningNamed)
		possible := direct
		if mixed && possible.Confidence >= chromaprintInconsistentConfidence {
			// Split and unsplit matches differ in length, which alone can
			// keep a theme the whole season shares from full confidence.
			possible.Confidence = chromaprintConsistentConfidence
		}
		if settled := input.SilencesRead && (corrects || restores); complete && silencesMissing && !settled &&
			(input.Candidate.holdsDisplacedCorrection() || input.canCorrectChapter(possible, g.OpeningNamed)) {
			needSilences = append(needSilences, id)
		}
		switch {
		case complete && restores:
			segments[id] = restored
		case corrects && input.SilencesRead:
			direct.Algorithm = markers.ChromaprintDisplacedAlgorithm
			if input.Candidate.correctsCopy() {
				direct.Algorithm = markers.ChromaprintDisplacedCopyAlgorithm
			}
			segments[id] = direct
		default:
			if anchor, ok := placed[id]; ok {
				segments[id] = anchor
			}
		}
	}
	return segments, needSilences
}

// A provider refresh can change a pair without changing the file.
// Revisit only groups with new evidence or a newly suspect chapter.
func (g candidateGroup) introReviewSignature(corrected map[int]bool) string {
	var parts signatureParts
	add := func(label string, fileID int, seconds ...float64) {
		buf := append(parts.buf, label...)
		buf = strconv.AppendInt(buf, int64(fileID), 10)
		for _, second := range seconds {
			buf = append(buf, ':')
			buf = appendSeconds(buf, second)
		}
		parts.buf = buf
		parts.end()
	}
	for _, c := range g.Candidates {
		if r := c.recap; r.prefix > 0 {
			add("recap:", c.FileID, r.prefix, r.chapter.Start, r.chapter.End)
		} else if corrected[c.FileID] || c.holdsDisplacedCorrection() {
			add("displaced:", c.FileID)
		} else if chapterClassIntro(c) {
			add("chapter:", c.FileID)
		}
		if c.providerIntro() {
			add("", c.FileID, *c.IntroStart, *c.IntroEnd)
			for _, r := range c.ProviderIntros {
				if r.Kind == models.MarkerSegmentIntro {
					add("", c.FileID, r.StartSeconds, r.EndSeconds)
				}
			}
		}
	}
	if len(parts.spans) == 0 {
		return ""
	}
	sum := parts.digest('|')
	return ":review=" + hex.EncodeToString(sum[:8])
}
