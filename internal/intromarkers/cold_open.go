package intromarkers

import (
	"context"
	"errors"
	"maps"
	"math"
	"strings"
	"time"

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
		return c.refinedColdOpen(chapter, theme, stored.End, cfg)
	default:
		return Segment{}, false
	}
}

func (c Candidate) refinedColdOpen(chapter, theme Segment, end float64, cfg Config) (Segment, bool) {
	cfg = cfg.normalized()
	extension := end - chapter.End
	theme.End = end
	theme.Algorithm = markers.ChromaprintColdOpenSilenceAlgorithm
	return theme, extension >= cfg.SilenceMinimumExtensionSeconds && extension <= cfg.SilenceMaximumExtensionSeconds &&
		end <= 180 && end <= c.DurationSeconds && validAdjustedSegment(theme, introProfile(cfg))
}

// The season comparison can move the start before the chapter ever gets a
// silence pass. Retry against the original chapter so failures keep their
// backoff, but only write a better end to the correction we actually read.
func (a *Analyzer) backfillColdOpen(ctx context.Context, c Candidate, chapter Segment, deadline time.Time, summary *RunSummary) {
	refined, ok := a.refineChapterSegment(ctx, c, chapter, deadline, summary)
	if !ok || refined.Algorithm != ChapterSilenceAlgorithm {
		return
	}
	theme := Segment{Start: *c.IntroStart, Confidence: chromaprintConsistentConfidence}
	timing, valid := c.refinedColdOpen(chapter, theme, refined.End, a.config)
	if !valid {
		a.recordSilenceAttempt(ctx, c, chapter, nil, summary)
		return
	}
	fp, err := a.repo.LoadFingerprint(ctx, c, a.config)
	if err != nil {
		summary.addFileError(c, err)
		a.recordSilenceAttempt(ctx, c, chapter, err, summary)
		return
	}
	// A later scan can replace a missing or stale fingerprint.
	if fp == nil || fp.FingerprintFormat != chromaprintSilenceFormat || fp.WindowStartSeconds != 0 || !windowCovers(*introInput(c, fp), timing) {
		a.recordSilenceAttempt(ctx, c, chapter, errors.New("intro fingerprint does not cover refined end"), summary)
		return
	}
	patch := introPatch(c, timing)
	patch.ReplaceScannerIntro = true
	applied, err := a.repo.PatchMarker(ctx, patch)
	if err != nil {
		summary.addFileError(c, err)
	} else if applied {
		summary.ChromaprintMarkersWritten++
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
