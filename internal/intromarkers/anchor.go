package intromarkers

import (
	"cmp"
	"math"
	"slices"

	"github.com/Silo-Server/silo-server/internal/markers"
	"github.com/Silo-Server/silo-server/internal/models"
)

// Anchor transfer places a file's intro from an episode of its season group
// whose intro bounds are already known: the file's own authored chapter, or a
// marker a person set. The anchor's fingerprint over its intro is found in the
// other file by the pair matcher, and its bounds move by that alignment, so
// the result carries the anchor's edges and not the edges of whatever audio
// the two files happen to share around the intro.
const (
	// anchorMinimumMatchShare is the share of an anchor's intro that must
	// match a file at one alignment before the anchor's bounds move there.
	anchorMinimumMatchShare = 0.4
	// anchorMaximumEpisodes is how many anchor episodes, nearest first, place
	// one file. Near episodes share the season's current intro when it
	// changes mid-season.
	anchorMaximumEpisodes = 5
	// anchorMaximumAttempts bounds the anchors tried for one file, so a
	// season of chapter files whose intro a file lacks stays cheap.
	anchorMaximumAttempts = 16
	// anchorConfidence rates a transferred intro like a season-consistent
	// Chromaprint intro: in replay it covered at least 80 percent of the
	// authored chapter as often as those did, 97 to 99 times in 100.
	anchorConfidence = chromaprintConsistentConfidence

	// anchorChapterSnapSeconds moves a transferred edge onto a chapter
	// boundary of its own file this close to it. A transferred edge is not
	// early or late on average, so the window is the same on both sides.
	anchorChapterSnapSeconds = 2.0

	// anchorDisplacedSeconds is how far both edges of a file's intro chapter
	// may lie, the same way, from the intro the season comparison found in
	// that file before the chapter is no anchor (displacedChapter).
	anchorDisplacedSeconds = 5.0

	anchorMinimumRunSeconds     = 5.0
	anchorMaximumRunSeconds     = 400.0
	anchorMinimumTemplatePoints = 20
)

// introAnchor is a file with trusted intro bounds and the fingerprint points
// that cover them.
type introAnchor struct {
	candidate Candidate
	bounds    Segment
	// template holds the anchor's points over bounds; templateStart is the
	// media time of its first point.
	template      []uint32
	templateStart float64
}

// newIntroAnchor cuts the points of input that cover bounds. It reports false
// when the fingerprint window holds too little of bounds to match on.
func newIntroAnchor(input fingerprintInput, bounds Segment) (introAnchor, bool) {
	lo := max(0, int(math.Floor((bounds.Start-input.WindowStart)/exactChromaprintHopSeconds)))
	hi := min(len(input.Points), int(math.Ceil((bounds.End-input.WindowStart)/exactChromaprintHopSeconds)))
	if hi-lo < anchorMinimumTemplatePoints {
		return introAnchor{}, false
	}
	return introAnchor{
		candidate:     input.Candidate,
		bounds:        bounds,
		template:      input.Points[lo:hi],
		templateStart: input.WindowStart + float64(lo)*exactChromaprintHopSeconds,
	}, true
}

// chapterIntroAnchors returns the inputs whose own chapters mark an intro,
// read as the chapter step reads them: openingNamed is the season group's
// openingNamedGroups entry. compared holds the season comparison's intros by
// file ID; a chapter it shows to be displaced is left out.
func chapterIntroAnchors(inputs []fingerprintInput, openingNamed bool, compared map[int]Segment) []introAnchor {
	var anchors []introAnchor
	for _, input := range inputs {
		segment, ok := DetectChapterIntro(input.Candidate.Chapters, openingNamed)
		if !ok {
			continue
		}
		if shared, ok := compared[input.Candidate.FileID]; ok && displacedChapter(segment, shared) {
			continue
		}
		if anchor, ok := newIntroAnchor(input, segment); ok {
			anchors = append(anchors, anchor)
		}
	}
	return anchors
}

// displacedChapter reports whether shared, the intro the season comparison
// found in a file, is the file's intro chapter moved as a whole: both edges
// off the same way by more than anchorDisplacedSeconds and by about the same
// amount. Audio the season shares has the chapter's length there but starts
// and ends elsewhere, as when the chapters were authored for another cut of
// the episode. This alone rules out using the chapter as an anchor.
// Correcting the file itself also requires evidence of a recap offset.
func displacedChapter(chapter, shared Segment) bool {
	start, end := shared.Start-chapter.Start, shared.End-chapter.End
	return math.Abs(start) > anchorDisplacedSeconds && math.Abs(end) > anchorDisplacedSeconds &&
		start*end > 0 && math.Abs(start-end) <= introClusterEdgeTolSeconds
}

// chapterIntroDisplaced reports whether the candidate's stored intro came from
// its own chapters and lies a whole block away from shared, the placement the
// season's own comparison found in the same file (displacedChapter, applied to
// the marker the file would be served rather than to an anchor).
//
// A chapter list is authored against one cut of an episode. Where it belongs to
// another cut, the chapter still names the intro but both of its edges sit an
// intro-length away from the audio every file of the season shares. Such a
// chapter is stored at chapter confidence, which outranks the comparison in the
// marker writer, so nothing else would ever move it: the file keeps a placement
// no other file of the season agrees with, and each client that reads it
// submits the same wrong block back with the season's real one.
func chapterIntroDisplaced(candidate Candidate, shared Segment) (Segment, bool) {
	stored := candidate.marker(kindIntro)
	if !stored.present() || stored.Algorithm == nil || stored.Start == nil || stored.End == nil {
		return Segment{}, false
	}
	if !slices.Contains(fileChapterIntroAlgorithms, *stored.Algorithm) {
		return Segment{}, false
	}
	chapter := Segment{Start: *stored.Start, End: *stored.End}
	if !displacedChapter(chapter, shared) {
		return Segment{}, false
	}
	return chapter, true
}

// manualIntroAnchors returns the inputs whose stored intro a person set and
// whose length an intro may have.
func manualIntroAnchors(inputs []fingerprintInput, profile matchProfile) []introAnchor {
	var anchors []introAnchor
	for _, input := range inputs {
		if !input.Candidate.hasManualMarker(kindIntro) {
			continue
		}
		bounds := Segment{Start: *input.Candidate.IntroStart, End: *input.Candidate.IntroEnd}
		if !validAdjustedSegment(bounds, profile) {
			continue
		}
		if anchor, ok := newIntroAnchor(input, bounds); ok {
			anchors = append(anchors, anchor)
		}
	}
	return anchors
}

// hasManualMarker reports whether a person placed the candidate's marker of
// kind. A manual clear has no bounds and is not one. Neither is a save that
// kept a provider's marker (markers.ManualWithheldAlgorithm): intros placed
// from it would carry that provider's data to other episodes, where the
// contribution rules no longer withhold it.
func (c Candidate) hasManualMarker(kind markerKind) bool {
	m := c.marker(kind)
	return m.present() && c.effectiveSource(kind) == models.MarkerSourceManual &&
		(m.Algorithm == nil || *m.Algorithm != markers.ManualWithheldAlgorithm)
}

// holdsAnchorIntro reports whether the candidate's stored intro was placed
// from an anchor.
func (c Candidate) holdsAnchorIntro() bool {
	algorithm := c.marker(kindIntro).Algorithm
	return algorithm != nil && *algorithm == ChromaprintAnchorAlgorithm
}

// locate finds the anchor's intro in target and returns the anchor's bounds
// moved by the alignment and the share of the intro that matched there. The
// alignment is the one whose runs together match the most, weighted by
// quality, so a single longer run elsewhere, such as a cue the episode
// repeats, does not hide an intro that matches in several parts.
func (a introAnchor) locate(target fingerprintInput) (Segment, float64, bool) {
	runs := comparePairRefined(a.template, target.Points, anchorMinimumRunSeconds, anchorMaximumRunSeconds)
	type alignment struct{ offset, length, score float64 }
	byShift := map[int]alignment{}
	for _, run := range runs {
		// A run's left times count from the template's first point and its
		// right times from the target's window.
		offset := run.Right.Start - run.Left.Start
		shift := int(math.Round(offset / exactChromaprintHopSeconds))
		length := run.Left.End - run.Left.Start
		at := byShift[shift]
		byShift[shift] = alignment{offset: offset, length: at.length + length, score: at.score + length*run.Quality}
	}
	var best alignment
	bestShift := 0
	for shift, at := range byShift {
		if at.score > best.score || (at.score == best.score && shift < bestShift) {
			best, bestShift = at, shift
		}
	}
	if best.score == 0 {
		return Segment{}, 0, false
	}
	delta := target.WindowStart + best.offset - a.templateStart
	segment := Segment{Start: a.bounds.Start + delta, End: a.bounds.End + delta}
	if segment.Start < 0 {
		segment.Start = 0
	}
	if target.Candidate.DurationSeconds > 0 && segment.End > target.Candidate.DurationSeconds {
		segment.End = target.Candidate.DurationSeconds
	}
	return segment, best.length / (a.bounds.End - a.bounds.Start), true
}

// anchorPlacement is where one anchor episode puts a file's intro.
type anchorPlacement struct {
	episode string
	segment Segment
	share   float64
}

// transferAnchorIntros places the intro of every input that is not itself an
// anchor from the anchors nearest to it in episode order. Each anchor episode
// counts once, by the version that matched best. The intro is the median of
// the placements that agree (agreedPlacement), with each edge moved onto a
// chapter boundary of the file that lies within anchorChapterSnapSeconds. A
// file no anchor matches is left out.
func transferAnchorIntros(inputs []fingerprintInput, anchors []introAnchor, profile matchProfile) map[int]Segment {
	if len(anchors) == 0 {
		return nil
	}
	anchorFiles := make(map[int]struct{}, len(anchors))
	for _, anchor := range anchors {
		anchorFiles[anchor.candidate.FileID] = struct{}{}
	}
	transferred := map[int]Segment{}
	nearest := slices.Clone(anchors)
	for _, target := range inputs {
		if _, isAnchor := anchorFiles[target.Candidate.FileID]; isAnchor {
			continue
		}
		distance := func(a introAnchor) int {
			return absInt(a.candidate.EpisodeNumber - target.Candidate.EpisodeNumber)
		}
		slices.SortFunc(nearest, func(a, b introAnchor) int {
			return cmp.Or(cmp.Compare(distance(a), distance(b)), cmp.Compare(a.candidate.FileID, b.candidate.FileID))
		})
		// placements holds one entry per anchor episode, nearest first.
		var placements []anchorPlacement
		for attempt, anchor := range nearest {
			if attempt == anchorMaximumAttempts || len(placements) == anchorMaximumEpisodes {
				break
			}
			segment, share, ok := anchor.locate(target)
			if !ok || share < anchorMinimumMatchShare || !validAdjustedSegment(segment, profile) {
				continue
			}
			placed := anchorPlacement{episode: anchor.candidate.EpisodeID, segment: segment, share: share}
			if i := slices.IndexFunc(placements, func(p anchorPlacement) bool { return p.episode == placed.episode }); i < 0 {
				placements = append(placements, placed)
			} else if share > placements[i].share {
				placements[i] = placed
			}
		}
		segment, ok := agreedPlacement(placements)
		if !ok {
			continue
		}
		segment.Start = nearChapterBoundary(segment.Start, target.Candidate.Chapters)
		segment.End = nearChapterBoundary(segment.End, target.Candidate.Chapters)
		if !validAdjustedSegment(segment, profile) {
			continue
		}
		segment.Confidence = anchorConfidence
		segment.Algorithm = ChromaprintAnchorAlgorithm
		transferred[target.Candidate.FileID] = segment
	}
	return transferred
}

// nearChapterBoundary returns the chapter boundary nearest to value within
// anchorChapterSnapSeconds, or value when there is none.
func nearChapterBoundary(value float64, chapters []models.MediaChapter) float64 {
	nearest, reach := value, anchorChapterSnapSeconds
	for _, chapter := range chapters {
		for _, boundary := range [2]float64{chapter.StartSeconds, chapter.EndSeconds} {
			if distance := math.Abs(boundary - value); distance <= reach {
				nearest, reach = boundary, distance
			}
		}
	}
	return nearest
}

// agreedPlacement reduces the placements of a file's intro, nearest anchor
// first, to one. Placements within introClusterEdgeTolSeconds of one another
// on both edges agree; the group the most anchor episodes agree on wins, the
// nearest anchor's on a tie, and the intro is its median. Anchors that put
// the intro in different places, as when the theme also plays in a recap or
// one chapter is wrong, are therefore never averaged together.
func agreedPlacement(placements []anchorPlacement) (Segment, bool) {
	var starts, ends []float64
	for _, center := range placements {
		var agreeStarts, agreeEnds []float64
		for _, other := range placements {
			if math.Abs(other.segment.Start-center.segment.Start) <= introClusterEdgeTolSeconds &&
				math.Abs(other.segment.End-center.segment.End) <= introClusterEdgeTolSeconds {
				agreeStarts = append(agreeStarts, other.segment.Start)
				agreeEnds = append(agreeEnds, other.segment.End)
			}
		}
		if len(agreeStarts) > len(starts) {
			starts, ends = agreeStarts, agreeEnds
		}
	}
	if len(starts) == 0 {
		return Segment{}, false
	}
	return Segment{Start: medianSeconds(starts), End: medianSeconds(ends)}, true
}
