package intromarkers

import (
	"maps"
	"math"
	"strings"

	"github.com/Silo-Server/silo-server/internal/markers"
)

func (c Candidate) leadingIntro() bool {
	return !c.correctsCopy() && len(c.Chapters) > 0 && c.Chapters[0].StartSeconds == 0 &&
		strings.EqualFold(normalizeChapterTitle(c.Chapters[0].Title), "Intro")
}

// The music must fit the authored chapter. A valid silence refinement
// moves only the skip destination. Remember which end we kept so a later
// probe cannot turn a changed chapter cut into a supposed refinement.
func (c Candidate) coldOpenTiming(chapter, theme Segment, cfg Config) (Segment, bool) {
	duration := chapter.End - theme.Start
	if !c.leadingIntro() || chapter.Start != 0 || theme.Start < duration || duration < shortIntroSeconds {
		return Segment{}, false
	}
	stored, current := currentChapterIntro(c, chapter, true)
	if !current {
		if !c.holdsColdOpenCorrection() || !c.marker(kindIntro).present() {
			return Segment{}, false
		}
		stored = Segment{End: *c.IntroEnd, Algorithm: *c.IntroMarkersAlgorithm}
	}
	switch stored.Algorithm {
	case ChapterAlgorithm, markers.ChromaprintColdOpenAlgorithm:
		theme.Algorithm = markers.ChromaprintColdOpenAlgorithm
		return theme, stored.End == chapter.End
	case ChapterSilenceAlgorithm, markers.ChromaprintColdOpenSilenceAlgorithm:
		cfg = cfg.normalized()
		extension := stored.End - chapter.End
		theme.End = stored.End
		theme.Algorithm = markers.ChromaprintColdOpenSilenceAlgorithm
		return theme, extension >= cfg.SilenceMinimumExtensionSeconds && extension <= cfg.SilenceMaximumExtensionSeconds &&
			stored.End <= 180 && stored.End <= c.DurationSeconds && validAdjustedSegment(theme, introProfile(cfg))
	default:
		return Segment{}, false
	}
}

// Check the actual pair alignments before chapter snapping. Equal-length
// matches elsewhere in the season need not be the same music.
func (g candidateGroup) correctColdOpens(pairs *seasonPairCollector, segments map[int]Segment, cfg Config) {
	if g.OpeningNamed || len(g.ManualAnchors) != 0 || len(pairs.ordered) != len(g.Candidates) || g.episodeCount < 3 {
		return
	}
	themes := make(map[int]Segment)
	for i, input := range pairs.ordered {
		if !input.SilencesRead || input.WindowStart != 0 {
			return
		}
		c := input.Candidate
		theme := segments[c.FileID]
		chapter, ok := DetectChapterIntro(c.Chapters, false)
		if !ok || theme.End != chapter.End || !comparisonMayContradictChapter(input, chapter, theme) {
			continue
		}
		if timing, valid := c.coldOpenTiming(chapter, theme, cfg); valid && windowCovers(input, timing) {
			themes[i] = timing
		}
	}
	if len(themes) < 3 {
		return
	}

	// An opening followed by a second shared cue is ambiguous. Even when
	// the latter wins the comparison, keep the full chapter.
	partners := make(map[int][]int)
	ambiguous := make(map[int]bool)
	// Compare each pair against the music, before the silence extension.
	music := func(i int) Segment {
		if _, eligible := themes[i]; !eligible {
			return Segment{}
		}
		return segments[pairs.ordered[i].Candidate.FileID]
	}
	for pair, runs := range pairs.pairCache {
		i, j := pair[0], pair[1]
		left, right := music(i), music(j)
		for _, run := range runs {
			if run.Left.Start < left.Start-introClusterEdgeTolSeconds {
				ambiguous[i] = true
			}
			if run.Right.Start < right.Start-introClusterEdgeTolSeconds {
				ambiguous[j] = true
			}
			if sameTitleRun(run.Left, left) && sameTitleRun(run.Right, right) {
				partners[i] = append(partners[i], j)
				partners[j] = append(partners[j], i)
			}
		}
	}
	confirmed := make(map[int]Segment)
	episodes := make(map[string]bool)
	for i, peers := range partners {
		if ambiguous[i] || !pairs.variedColdOpens(i, peers, themes, ambiguous) {
			continue
		}
		c := pairs.ordered[i].Candidate
		episodes[c.EpisodeID] = true
		confirmed[c.FileID] = themes[i]
	}
	// Provider answers can leave some files out. They count in the
	// denominator but never supply evidence or receive a correction.
	if len(episodes) >= 3 && float64(len(episodes)) >= minimumSeasonCoverage*float64(g.episodeCount) {
		maps.Copy(segments, confirmed)
	}
}

func sameTitleRun(run, theme Segment) bool {
	return theme.End > 0 && math.Abs(run.Start-theme.Start) <= anchorChapterSnapSeconds &&
		math.Abs(run.End-theme.End) <= anchorChapterSnapSeconds
}

// Require three distinct episodes with substantially different lead-ins.
// This rules out a fixed intro and two alternate cuts of one opening.
func (c *seasonPairCollector) variedColdOpens(i int, peers []int, themes map[int]Segment, ambiguous map[int]bool) bool {
	const minDifference = 10
	for n, j := range peers {
		if ambiguous[j] || math.Abs(themes[i].Start-themes[j].Start) < minDifference {
			continue
		}
		for _, k := range peers[:n] {
			if !ambiguous[k] && c.ordered[j].Candidate.EpisodeID != c.ordered[k].Candidate.EpisodeID &&
				math.Abs(themes[i].Start-themes[k].Start) >= minDifference && math.Abs(themes[j].Start-themes[k].Start) >= minDifference {
				return true
			}
		}
	}
	return false
}
