package intromarkers

import (
	"context"
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/Silo-Server/silo-server/internal/models"
)

// processCreditsChapters writes credits from authored chapters and copies
// them to other versions of the same episode. Chapter credits are
// authoritative. It needs no ffmpeg, so it runs on every file of a season the
// run checks; a file whose stored marker already matches is not written again.
// It withdraws chapter credits a file's chapters no longer produce and returns
// the IDs of those files, whose season groups must be analyzed again to
// replace them.
func (a *Analyzer) processCreditsChapters(ctx context.Context, candidates []Candidate) (RunSummary, map[int]struct{}) {
	summary := RunSummary{}
	sources := map[string][]chapterSourceMarker{}
	// unresolved are the indexes of the files whose own chapters mark no
	// credits.
	unresolved := make([]int, 0, len(candidates))
	withdrawn := map[int]struct{}{}
	withdraw := func(candidate Candidate) {
		if a.withdrawChapterCredits(ctx, candidate, &summary) {
			withdrawn[candidate.FileID] = struct{}{}
		}
	}

	for i, candidate := range candidates {
		if err := ctx.Err(); err != nil {
			summary.Errors = append(summary.Errors, err.Error())
			return summary, withdrawn
		}
		owned := candidate.ownsMarker(kindCredits)
		segment, ok := DetectChapterCredits(candidate.Chapters, candidate.DurationSeconds, false)
		if !ok {
			if owned {
				unresolved = append(unresolved, i)
			}
			continue
		}
		// A file's chapters can place credits on its other versions even
		// when its own marker came from a higher-priority source, and
		// replace its own online credits rated below them.
		sources[candidate.EpisodeID] = append(sources[candidate.EpisodeID], chapterSourceMarker{candidate: candidate, segment: segment})
		if (owned || candidate.yieldsToChapter(kindCredits, segment)) && a.patchCredits(ctx, candidate, segment, &summary) {
			summary.CreditsChapterMarkersWritten++
		}
	}

	for _, index := range unresolved {
		candidate := candidates[index]
		if err := ctx.Err(); err != nil {
			summary.Errors = append(summary.Errors, err.Error())
			return summary, withdrawn
		}
		source, ok := closestCreditsSource(sources[candidate.EpisodeID], candidate)
		if !ok {
			withdraw(candidate)
			continue
		}
		segment, ok := copyCreditsToVersion(source, candidate)
		if !ok {
			summary.CreditsRejected++
			withdraw(candidate)
			continue
		}
		if a.patchCredits(ctx, candidate, segment, &summary) {
			summary.CreditsVersionMarkersCopied++
		}
	}
	return summary, withdrawn
}

// chapterCreditsAlgorithms are the credits results placed from chapters: a
// file's own, and a copy from another version of its episode.
var chapterCreditsAlgorithms = []string{CreditsChapterAlgorithm, CreditsVersionCopyAlgorithm}

// withdrawChapterCredits clears a file's credits when local analysis placed
// them from chapters that no longer produce them, as after a change to the
// chapter title rules or a remux, and reports whether it did. A chapter
// result outranks every audio and video result, so left in place it would
// keep its stale range for good.
func (a *Analyzer) withdrawChapterCredits(ctx context.Context, candidate Candidate, summary *RunSummary) bool {
	stored := candidate.marker(kindCredits)
	if !stored.present() || stored.Algorithm == nil || !slices.Contains(chapterCreditsAlgorithms, *stored.Algorithm) ||
		candidate.effectiveSource(kindCredits) != models.MarkerSourceScanner {
		return false
	}
	withdrawn, err := a.repo.WithdrawMarker(ctx, MarkerWithdrawal{
		Kind:         kindCredits,
		ExpectedFile: candidate.expectedFile(),
		FileID:       candidate.FileID,
		Algorithm:    *stored.Algorithm,
	})
	if err != nil {
		summary.addFileError(candidate, err)
		a.logger.WarnContext(ctx, "credits chapter marker withdrawal failed", "file_id", candidate.FileID, "algorithm", *stored.Algorithm, "error", err)
		return false
	}
	if withdrawn {
		summary.CreditsChapterMarkersWithdrawn++
	}
	return withdrawn
}

// closestCreditsSource returns the chapter source whose duration is closest
// to target's among the sources a copy may come from, so each version of an
// episode is placed from the version it matches.
func closestCreditsSource(sources []chapterSourceMarker, target Candidate) (chapterSourceMarker, bool) {
	var best chapterSourceMarker
	found := false
	for _, source := range sources {
		if !compatibleEpisodeVersionDuration(source.candidate, target) {
			continue
		}
		if !found || math.Abs(source.candidate.DurationSeconds-target.DurationSeconds) <
			math.Abs(best.candidate.DurationSeconds-target.DurationSeconds) {
			best, found = source, true
		}
	}
	return best, found
}

// copyCreditsToVersion places a chapter credits result on another version of
// the same episode whose duration is within
// episodeVersionCopyDurationToleranceSeconds. Versions usually differ by what
// precedes the credits, such as studio logos, so the copy keeps its distance
// from the end of the file, and credits that ran to the end of the source run
// to the end of the target.
func copyCreditsToVersion(source chapterSourceMarker, target Candidate) (Segment, bool) {
	if !compatibleEpisodeVersionDuration(source.candidate, target) {
		return Segment{}, false
	}
	sourceDuration, duration := source.candidate.DurationSeconds, target.DurationSeconds
	segment := Segment{
		Start:      duration - (sourceDuration - source.segment.Start),
		End:        duration - (sourceDuration - source.segment.End),
		Confidence: creditsVersionCopyConfidence,
		Algorithm:  CreditsVersionCopyAlgorithm,
	}
	if reachesEOF(source.segment.End, sourceDuration) {
		segment.End = duration
	}
	return applyCreditsGuards(segment, target, creditsLimitsFor(false))
}

// analyzeCreditsGroup places the credits of a season group's files from
// their tail evidence: the season's tail audio compared across episodes, and
// each file's tail keyframes and silences when opts.creditsTail is set. A
// group of one episode has no audio to compare and uses video alone. Files
// with chapter credits were settled by processCreditsChapters, which wins.
func (a *Analyzer) analyzeCreditsGroup(ctx context.Context, group candidateGroup, opts analyzeGroupOptions) (RunSummary, error) {
	summary := RunSummary{}
	state := SeasonState{
		SeasonID:         group.SeasonID,
		MediaFolderID:    group.MediaFolderID,
		AnalysisGroupKey: group.AnalysisGroupKey,
		InputSignature:   creditsInputSignature(group.Candidates),
		EpisodeCount:     distinctEpisodeCount(group.Candidates),
		FileCount:        len(group.Candidates),
	}
	analysisHash := CreditsAnalysisConfigHash(opts.creditsTail)
	if !opts.force && !anyCandidateIn(group.Candidates, opts.unsettledFileIDs) {
		for _, hash := range creditsSettledHashes(opts.creditsTail) {
			existing, err := a.repo.LoadSeasonState(ctx, state, hash)
			if err != nil {
				return summary, err
			}
			if creditsStateStands(existing, hash == analysisHash, state.InputSignature, time.Now()) {
				summary.CreditsGroupsSkipped++
				return summary, nil
			}
		}
	}
	if opts.persistState {
		if err := a.recordAttempt(ctx, kindCredits, state); err != nil {
			return summary, err
		}
	}

	targets := creditsTargets(group.Candidates, opts.patchFileIDs)
	inputs, err := a.ensureCreditsInputs(ctx, group.Candidates, creditsInputOptions{
		fingerprints: state.EpisodeCount >= 2,
		tails:        opts.creditsTail,
		tailFileIDs:  candidateFileIDs(targets),
	})
	summary.CreditsFingerprintCacheHits += inputs.fingerprintCounts.hits
	summary.CreditsFingerprintsComputed += inputs.fingerprintCounts.computed
	summary.CreditsFingerprintErrors += inputs.fingerprintCounts.failed
	summary.CreditsTailCacheHits += inputs.tailCounts.hits
	summary.CreditsTailScansComputed += inputs.tailCounts.computed
	summary.CreditsTailScanErrors += inputs.tailCounts.failed
	summary.CreditsTailUnusable += inputs.tailCounts.unusable
	counts := inputs.fingerprintCounts
	counts.failed += inputs.tailCounts.failed
	counts.deferred += inputs.tailCounts.deferred
	persist := func(status string) error {
		settleSeasonState(&state, status, counts)
		if !opts.persistState {
			return nil
		}
		return a.repo.UpsertSeasonState(ctx, state, analysisHash)
	}
	if err != nil {
		state.Status = seasonStatusFailed
		state.LastError = err.Error()
		if opts.persistState {
			_ = a.repo.UpsertSeasonState(ctx, state, analysisHash)
		}
		summary.Errors = append(summary.Errors, err.Error())
		return summary, err
	}

	errorsBefore := len(summary.Errors)
	found := 0
	written := 0
	matches := matchSeasonCredits(inputs)
	for _, candidate := range targets {
		if err := ctx.Err(); err != nil {
			return summary, err
		}
		placement := placeSeasonCredits(candidate, matches, inputs)
		if !placement.Placed {
			if placement.Evidence.Audio != nil {
				summary.CreditsRejected++
			}
			continue
		}
		segment := placement.Segment
		found++
		if !a.patchCredits(ctx, candidate, segment, &summary) {
			continue
		}
		written++
		switch segment.Algorithm {
		case CreditsAudioVideoAlgorithm:
			summary.CreditsAudioVideoMarkersWritten++
		case CreditsVideoAlgorithm:
			summary.CreditsVideoMarkersWritten++
		default:
			summary.CreditsAudioMarkersWritten++
		}
	}
	if err := ctx.Err(); err != nil {
		return summary, err
	}
	if found == 0 {
		summary.CreditsGroupsNotFound++
		return summary, persist(seasonStatusNotFound)
	}
	state.MarkersWritten = written
	// A marker that failed to write leaves the group unsettled, so the next
	// run writes it instead of skipping the group until its inputs change.
	if failed := len(summary.Errors) - errorsBefore; failed > 0 {
		state.LastError = fmt.Sprintf("credits marker write failed for %d file(s)", failed)
		return summary, persist(seasonStatusFailed)
	}
	return summary, persist(seasonStatusComplete)
}

// creditsTargets returns the candidates tail evidence places credits on: those
// in patchFileIDs (every one when nil) without chapter credits of their own.
func creditsTargets(candidates []Candidate, patchFileIDs map[int]struct{}) []Candidate {
	var targets []Candidate
	for _, candidate := range candidates {
		if !shouldPatchGroupFile(candidate.FileID, patchFileIDs) {
			continue
		}
		if _, ok := DetectChapterCredits(candidate.Chapters, candidate.DurationSeconds, false); ok {
			continue
		}
		targets = append(targets, candidate)
	}
	return targets
}

// creditsPlacement is what a season group's tail evidence says about the
// credits of one file.
type creditsPlacement struct {
	Evidence creditsEvidence
	// Segment holds the credits when Placed is set.
	Segment Segment
	Placed  bool
	// UnsnappedStart is the start before snapCreditsStartToChapter.
	UnsnappedStart float64
}

// matchSeasonCredits compares the tail fingerprints of a season group across
// its episodes. It gives each input its tail's silences first.
func matchSeasonCredits(inputs creditsInputs) map[int]seasonMatch {
	if distinctFingerprintEpisodeCount(inputs.fingerprints) < 2 {
		return nil
	}
	for i := range inputs.fingerprints {
		if tail := inputs.tails[inputs.fingerprints[i].Candidate.FileID]; tail != nil {
			inputs.fingerprints[i].Silences = tail.Silences
		}
	}
	return matchSeason(inputs.fingerprints, creditsProfile())
}

// placeSeasonCredits places the credits of one file from its season's
// matchSeasonCredits and its own tail. It reads nothing but its arguments, so
// markerbench replays it over exported evidence. The evidence it returns holds
// every classified keyframe of the tail, so callers place one file at a time.
func placeSeasonCredits(candidate Candidate, matches map[int]seasonMatch, inputs creditsInputs) creditsPlacement {
	limits := creditsLimitsFor(false)
	var placement creditsPlacement
	if match, ok := matches[candidate.FileID]; ok {
		audio := creditsAudioFor(match, creditsProfile())
		placement.Evidence.Audio = &audio
	}
	if tail := inputs.tails[candidate.FileID]; tail != nil {
		placement.Evidence.Keyframes = classifyKeyframes(tail.Frames, true)
		placement.Evidence.Silences = tail.Silences
	}
	if placement.Evidence.Audio == nil && len(placement.Evidence.Keyframes) == 0 {
		return placement
	}
	segment, ok := combineCredits(candidate, placement.Evidence, limits)
	if !ok {
		return placement
	}
	placement.UnsnappedStart = segment.Start
	placement.Segment = snapCreditsStartToChapter(segment, candidate, limits)
	placement.Placed = true
	return placement
}

// patchCredits writes a credits segment onto the candidate's file unless its
// stored credits already match, and reports whether the write applied.
// Errors are recorded in summary.
func (a *Analyzer) patchCredits(ctx context.Context, candidate Candidate, segment Segment, summary *RunSummary) bool {
	applied, err := a.writeCredits(ctx, candidate, segment)
	if err != nil {
		a.creditsPatchFailed(ctx, candidate, segment, err, summary)
		return false
	}
	return applied
}

// creditsPatchFailed records a failed credits write in summary.
func (a *Analyzer) creditsPatchFailed(ctx context.Context, candidate Candidate, segment Segment, err error, summary *RunSummary) {
	summary.addFileError(candidate, err)
	a.logger.WarnContext(ctx, "credits marker patch failed", "file_id", candidate.FileID, "algorithm", segment.Algorithm, "error", err)
}

// writeCredits writes a credits segment onto the candidate's file unless its
// stored credits already match, and reports whether the write applied.
func (a *Analyzer) writeCredits(ctx context.Context, candidate Candidate, segment Segment) (bool, error) {
	if candidate.marker(kindCredits).matches(segment) {
		return false, nil
	}
	return a.repo.PatchMarker(ctx, MarkerPatch{
		Kind:         kindCredits,
		ExpectedFile: candidate.expectedFile(),
		FileID:       candidate.FileID,
		Start:        segment.Start,
		End:          segment.End,
		Source:       models.MarkerSourceScanner,
		Confidence:   segment.Confidence,
		Algorithm:    segment.Algorithm,
		DetectedAt:   time.Now().UTC(),
	})
}

// storedMarkerTolerance is the boundary difference below which a stored
// marker already holds a result. It matches the marker writer's tolerance.
const storedMarkerTolerance = 0.5

// matches reports whether the stored marker already holds segment, from the
// same algorithm with the same confidence, so writing it again would change
// nothing.
func (m candidateMarker) matches(segment Segment) bool {
	return m.present() && m.Algorithm != nil && *m.Algorithm == segment.Algorithm &&
		m.Confidence != nil && *m.Confidence == segment.Confidence &&
		math.Abs(*m.Start-segment.Start) <= storedMarkerTolerance &&
		math.Abs(*m.End-segment.End) <= storedMarkerTolerance
}
