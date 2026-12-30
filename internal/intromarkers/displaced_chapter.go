package intromarkers

import (
	"context"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/markers"
	"github.com/Silo-Server/silo-server/internal/models"
)

func introPatch(c Candidate, segment Segment) MarkerPatch {
	return MarkerPatch{
		Kind: kindIntro, ExpectedFile: c.expectedFile(), FileID: c.FileID,
		Start: segment.Start, End: segment.End, Source: models.MarkerSourceScanner,
		Confidence: segment.Confidence, Algorithm: segment.Algorithm,
		// The comparison can see this write before the next database read.
		DetectedAt: time.Now().UTC().Truncate(time.Microsecond),
	}
}

// Use the exact result just stored when copying or comparing in the same pass.
func (c *Candidate) applyIntroPatch(patch MarkerPatch) {
	c.IntroStart, c.IntroEnd = &patch.Start, &patch.End
	c.IntroMarkersSource, c.IntroMarkersAlgorithm = &patch.Source, &patch.Algorithm
	c.IntroMarkersConfidence, c.IntroMarkersDetectedAt = &patch.Confidence, &patch.DetectedAt
	c.ProviderIntros = nil
}

// When a comparison no longer finds an intro, the file may still have a
// usable chapter outside the sample. Replace the observed audio atomically
// so a failed write leaves the old timing in place for the retry.
func (a *Analyzer) reconcileUnmatchedIntro(ctx context.Context, c Candidate, openingNamed bool, summary *RunSummary) error {
	m := c.marker(kindIntro)
	if !m.present() || m.Algorithm == nil || !strings.HasPrefix(*m.Algorithm, chromaprintAlgorithmFamily) || c.effectiveSource(kindIntro) != models.MarkerSourceScanner {
		return nil
	}
	var applied bool
	var err error
	chapter, ok := DetectChapterIntro(c.Chapters, openingNamed)
	if c.holdsDisplacedCorrection() && c.recap.prefix == 0 {
		// Losing a match cannot validate a copy. Clearing the correction
		// would let the next chapter pass copy the same bounds back.
		if !ok && c.correctsCopy() {
			return nil
		}
		if own, present := c.correctionChapter(openingNamed); present && c.audioContradicts(own, a.config) {
			return nil
		}
	}
	if ok && c.recap.prefix == 0 && !c.holdsRecapCorrection() {
		patch := introPatch(c, chapter)
		patch.ReplaceScannerIntro = true
		applied, err = a.repo.PatchMarker(ctx, patch)
		if applied {
			summary.ChapterMarkersWritten++
		}
	} else {
		applied, err = a.repo.WithdrawMarker(ctx, MarkerWithdrawal{
			Kind: kindIntro, ExpectedFile: c.expectedFile(), FileID: c.FileID, Algorithm: *m.Algorithm,
		})
	}
	if err != nil {
		summary.addFileError(c, err)
		a.logger.WarnContext(ctx, "reconciling unmatched intro failed", "file_id", c.FileID, "algorithm", *m.Algorithm, "error", err)
		return err
	}
	if applied {
		summary.ChromaprintMarkersWithdrawn++
	}
	return nil
}

func (c Candidate) holdsDisplacedCorrection() bool {
	return c.IntroMarkersAlgorithm != nil && markers.IsDisplacedIntro(*c.IntroMarkersAlgorithm) && c.effectiveSource(kindIntro) == models.MarkerSourceScanner
}

func (c Candidate) correctsCopy() bool {
	return c.IntroMarkersAlgorithm != nil && (*c.IntroMarkersAlgorithm == EpisodeVersionCopyAlgorithm ||
		*c.IntroMarkersAlgorithm == markers.ChromaprintDisplacedCopyAlgorithm)
}

// A peer's Opening can come and go. Check both readings of the same
// chapter list so a change in peers cannot hide a rejected chapter.
func (c Candidate) correctionChapter(openingNamed bool) (Segment, bool) {
	audio := Segment{Start: *c.IntroStart, End: *c.IntroEnd}
	own, ok := DetectChapterIntro(c.Chapters, false)
	if !ok || displacedChapter(own, audio) {
		return own, ok
	}
	opening, found := DetectChapterIntro(c.Chapters, true)
	if found && (openingNamed || displacedChapter(opening, audio)) {
		return opening, true
	}
	return own, true
}

// mayCorrectEither reports whether a correction to audio may have rejected
// either of two chapters: the readings correctionChapter checks differ, and
// audio is displaced from both. A chapter outside the window was never
// compared, so no correction rejected it.
func (input fingerprintInput) mayCorrectEither(audio Segment) bool {
	own, ok := DetectChapterIntro(input.Candidate.Chapters, false)
	opening, found := DetectChapterIntro(input.Candidate.Chapters, true)
	return ok && found && own != opening &&
		windowCovers(input, own) && displacedChapter(own, audio) &&
		windowCovers(input, opening) && displacedChapter(opening, audio)
}

// A forced refresh can run without Chromaprint. Keep a strong season match
// over the same displaced chapter, but let a new chapter outside the audio
// window or with different bounds take effect.
func (c Candidate) audioContradicts(chapter Segment, cfg Config) bool {
	m := c.marker(kindIntro)
	end := analysisWindowEnd(c.DurationSeconds, cfg)
	return m.present() && chapter.End <= end && *m.End <= end && displacedChapter(chapter, Segment{Start: *m.Start, End: *m.End})
}

// Each file needs its own evidence, including copies from another version.
// A named recap has its own stricter offset check.
func (input fingerprintInput) canCorrectChapter(shared Segment, openingNamed bool) bool {
	c := input.Candidate
	if c.recap.prefix > 0 || shared.Confidence < chromaprintConsistentConfidence || !c.marker(kindIntro).present() {
		return false
	}
	chapter := Segment{Start: *c.IntroStart, End: *c.IntroEnd}
	if c.holdsDisplacedCorrection() {
		// A match can snap onto one of two chapters. Storing it would place a
		// chapter the correction may have rejected, and hide that from the
		// next run.
		if input.mayCorrectEither(chapter) && !input.mayCorrectEither(shared) {
			return false
		}
		// A later comparison can match only part of the theme. Check the
		// duration against the authored chapter, or the last verified match
		// when the original marker was a copy.
		if own, ok := c.correctionChapter(openingNamed); ok {
			chapter = own
		}
		return comparisonMayContradictChapter(input, chapter, shared) &&
			math.Abs((shared.End-shared.Start)-(chapter.End-chapter.Start)) <= introClusterEdgeTolSeconds
	}
	if !chapterClassIntro(c) {
		return false
	}
	if *c.IntroMarkersAlgorithm != EpisodeVersionCopyAlgorithm {
		// Silence refinement can extend the stored end past the authored cut.
		detected, ok := DetectChapterIntro(c.Chapters, openingNamed)
		if !ok || !c.marker(kindIntro).startsAt(detected) {
			return false
		}
		chapter = detected
	}
	return comparisonMayContradictChapter(input, chapter, shared) && displacedChapter(chapter, shared)
}

// confirmedChapter returns the chapter intro of a file that holds a correction,
// when shared starts where that chapter does. The correction is then wrong, as
// when it was made on a fingerprint cached without silences: a studio logo
// joined to the theme moves the match early at both ends. A chapter that is not
// the one the correction rejected proves nothing about it, so neither chapter is
// restored when either may be that one.
func (input fingerprintInput) confirmedChapter(shared Segment, openingNamed bool) (Segment, bool) {
	c := input.Candidate
	if !input.SilencesRead || !c.holdsDisplacedCorrection() || !c.marker(kindIntro).present() {
		return Segment{}, false
	}
	if input.mayCorrectEither(Segment{Start: *c.IntroStart, End: *c.IntroEnd}) {
		return Segment{}, false
	}
	chapter, ok := DetectChapterIntro(c.Chapters, openingNamed)
	rejected, _ := c.correctionChapter(openingNamed)
	return chapter, ok && chapter == rejected && comparisonMayContradictChapter(input, chapter, shared) &&
		math.Abs(shared.Start-chapter.Start) <= anchorDisplacedSeconds
}

// chapterClassIntro includes both the file's own chapter and copies from another version.
func chapterClassIntro(candidate Candidate) bool {
	stored := candidate.marker(kindIntro)
	if !stored.present() || stored.Algorithm == nil || candidate.effectiveSource(kindIntro) != models.MarkerSourceScanner {
		return false
	}
	return slices.Contains(fileChapterIntroAlgorithms, *stored.Algorithm) || *stored.Algorithm == EpisodeVersionCopyAlgorithm
}

// comparisonMayContradictChapter reports whether the comparison may replace a
// file's chapter intro with shared, the placement it found over the window of
// input. A match that is not the season-wide 0.90 kind may be a short cue a
// handful of episodes share, and a chapter outside the window was never
// compared at all.
func comparisonMayContradictChapter(input fingerprintInput, chapter, shared Segment) bool {
	return shared.Confidence >= chromaprintConsistentConfidence &&
		windowCovers(input, chapter) && windowCovers(input, shared)
}

// windowCovers reports whether the fingerprinted window of input reaches
// segment, so the comparison could have found it there.
func windowCovers(input fingerprintInput, segment Segment) bool {
	end := input.WindowStart + float64(len(input.Points))*exactChromaprintHopSeconds
	return segment.Start >= input.WindowStart-storedMarkerTolerance && segment.End <= end+storedMarkerTolerance
}
