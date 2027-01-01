package tasks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/Silo-Server/silo-server/internal/markers"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/taskmanager"
)

// ContributionRunner lists the providers that share automatically or take
// manual corrections and submits a file's eligible markers (satisfied by
// *markers.ContributionService).
type ContributionRunner interface {
	AutoContributors(ctx context.Context) ([]markers.AutoContributor, error)
	AmendContributors(ctx context.Context) ([]markers.AmendContributor, error)
	FailedSubmissionContributors(ctx context.Context) ([]markers.FailedSubmissionContributor, error)
	ContributeFile(ctx context.Context, file *models.MediaFile, opts markers.ContributeOptions) ([]markers.ContributionOutcome, error)
}

// ContributionCandidateSource lists local-marker files eligible for auto
// contribution and manual corrections to resend (satisfied by
// *markers.ContributionStore).
type ContributionCandidateSource interface {
	CandidateLocalMarkerFiles(ctx context.Context, kind markers.MarkerKind, providers []markers.AutoContributor, after *markers.ContributionCandidate, limit int) ([]markers.ContributionCandidate, error)
	CandidateManualCorrections(ctx context.Context, providers []markers.AmendContributor, after *markers.ContributionCandidate, limit int) ([]markers.ContributionCandidate, error)
	CandidateFailedManualSubmissions(ctx context.Context, providers []markers.FailedSubmissionContributor, after *markers.ContributionCandidate, limit int) ([]markers.ContributionCandidate, error)
}

// ContributionFileLoader loads files by id (satisfied by *scanner.FileRepository).
type ContributionFileLoader interface {
	GetByIDs(ctx context.Context, ids []int) ([]*models.MediaFile, error)
}

var _ taskmanager.StartSpreader = (*ContributeMarkersTask)(nil)

// ContributeMarkersTask submits high-confidence local intro and credits markers
// to providers that have auto-contribution enabled, and resends manual markers
// a save did not deliver: a correction to a provider that supports amend, and
// the marker itself to one that does not. It is a no-op when no provider opts
// in.
type ContributeMarkersTask struct {
	service    ContributionRunner
	candidates ContributionCandidateSource
	files      ContributionFileLoader
	wait       func(context.Context, time.Duration) error
}

const (
	contributionCandidateBatch = 500
	// contributionMaxInlineWait bounds the wait to retry the same marker.
	// A longer delay can be a block on this marker alone.
	contributionMaxInlineWait = 2 * time.Minute
	// contributionMaxRateLimitWaits caps consecutive short waits so a provider
	// that keeps answering "retry shortly" cannot hold the task open forever.
	contributionMaxRateLimitWaits = 20
	// contributionErrorBackoff doubles for each consecutive failed file.
	// A provider delay beyond contributionMaxErrorBackoff ends the run.
	contributionErrorBackoff    = 30 * time.Second
	contributionMaxErrorBackoff = 10 * time.Minute
	// One more failure ends the run, or just this provider's manual resends.
	contributionMaxErrorWaits = 8
)

// NewContributeMarkersTask constructs the task.
func NewContributeMarkersTask(service ContributionRunner, candidates ContributionCandidateSource, files ContributionFileLoader) *ContributeMarkersTask {
	return &ContributeMarkersTask{service: service, candidates: candidates, files: files, wait: sleepContext}
}

func sleepContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (t *ContributeMarkersTask) Key() string  { return "contribute_markers" }
func (t *ContributeMarkersTask) Name() string { return "Share detected markers" }
func (t *ContributeMarkersTask) Description() string {
	return "Sends eligible intros and credits detected on this server to providers with automatic sharing enabled, and resends manual markers a save could not deliver."
}
func (t *ContributeMarkersTask) Category() taskmanager.TaskCategory {
	return taskmanager.TaskCategoryLibrary
}
func (t *ContributeMarkersTask) IsHidden() bool { return false }

func (t *ContributeMarkersTask) DefaultTriggers() []taskmanager.TriggerConfig {
	// Runs after the 03:30 local-detection task so freshly detected markers are
	// eligible the same night.
	return []taskmanager.TriggerConfig{{Type: taskmanager.TriggerTypeDaily, TimeOfDay: "04:00"}}
}

// StartSpread spreads scheduled runs over the four hours after their
// configured time. Servers in one time zone would otherwise all submit to a
// shared provider at 04:00.
func (t *ContributeMarkersTask) StartSpread() time.Duration { return 4 * time.Hour }

func (t *ContributeMarkersTask) Execute(ctx context.Context, progress taskmanager.ProgressReporter) error {
	if t.service == nil || t.candidates == nil || t.files == nil {
		progress.Report(100, "Contribution is not configured")
		return nil
	}

	providers, err := t.service.AutoContributors(ctx)
	if err != nil {
		return fmt.Errorf("load marker sharing settings: %w", err)
	}
	amenders, err := t.service.AmendContributors(ctx)
	if err != nil {
		return fmt.Errorf("load marker sharing settings: %w", err)
	}
	resenders, err := t.service.FailedSubmissionContributors(ctx)
	if err != nil {
		return fmt.Errorf("load marker sharing settings: %w", err)
	}
	if len(providers) == 0 && len(amenders) == 0 && len(resenders) == 0 {
		progress.Report(100, "No provider has auto-contribution enabled")
		return nil
	}

	var state contributionState
	// A canceled wait or a failed lookup can leave a provider delay pending.
	// Publish the final counts and any outstanding delay on every exit.
	defer state.writeResult(progress)

	// Manual markers first: there are fewer of them, and a backlog of local
	// markers must not hold them back when a provider's daily limit ends the
	// run. A provider that supports amend takes a correction of its earlier
	// submission; one that does not takes the marker again under its own claim.
	if len(amenders) > 0 {
		corrections := func(after *markers.ContributionCandidate) ([]markers.ContributionCandidate, error) {
			return t.candidates.CandidateManualCorrections(ctx, amenders, after, contributionCandidateBatch)
		}
		stopped, err := t.contributeCandidates(ctx, progress, func(markers.ContributionCandidate) markers.ContributeOptions {
			return markers.ContributeOptions{Corrections: true}
		}, corrections, &state)
		if err != nil {
			return err
		}
		if stopped {
			return state.counts.failedRun()
		}
	}
	// A resend carries the provider and the kind the candidate query named, so
	// a provider is never sent a marker another provider was missing, and never
	// a kind it already holds. Each provider gets its own pass, so a streak of
	// failures at one ends only its own resends, which wait for the next run.
	resendOpts := func(c markers.ContributionCandidate) markers.ContributeOptions {
		return markers.ContributeOptions{Manual: true, Provider: c.Provider, Segments: []markers.MarkerKind{c.Segment}}
	}
	if len(resenders) > 0 {
		// Corrections went to different providers that support amend.
		state.errorStreak = 0
	}
	for _, resender := range resenders {
		owedTo := []markers.FailedSubmissionContributor{resender}
		resends := func(after *markers.ContributionCandidate) ([]markers.ContributionCandidate, error) {
			return t.candidates.CandidateFailedManualSubmissions(ctx, owedTo, after, contributionCandidateBatch)
		}
		stopped, err := t.contributeCandidates(ctx, progress, resendOpts, resends, &state)
		if err != nil {
			return err
		}
		if stopped && !state.failing {
			return state.counts.failedRun()
		}
		// The next pass gets its own failure streak, but still owes the
		// longer of the provider delay and the backoff for the last file.
		state.failing, state.errorStreak = false, 0
	}
	// One pass per kind, intros first, so a pass asks each file for the one
	// segment it was selected for.
	for _, kind := range markers.AutoContributedKinds() {
		next := func(after *markers.ContributionCandidate) ([]markers.ContributionCandidate, error) {
			return t.candidates.CandidateLocalMarkerFiles(ctx, kind, providers, after, contributionCandidateBatch)
		}
		opts := markers.ContributeOptions{Segments: []markers.MarkerKind{kind}, Auto: true}
		stopped, err := t.contributeCandidates(ctx, progress, func(markers.ContributionCandidate) markers.ContributeOptions {
			return opts
		}, next, &state)
		if err != nil {
			return err
		}
		if stopped {
			// A run that stops early, at a usage limit or after a streak of
			// failed files, is still a failure if nothing went through.
			return state.counts.failedRun()
		}
	}

	counts := state.counts
	progress.Report(100, fmt.Sprintf("Contributed %d, skipped %d, invalid %d, failed %d", counts.submitted, counts.skipped(), counts.invalid, counts.failed))
	return counts.failedRun()
}

// failedRun ignores local skips when deciding whether every attempt failed.
// Conflicts and invalid markers are definitive answers from a provider.
func (c contributionCounts) failedRun() error {
	if c.submitted != 0 || c.conflicts != 0 || c.invalid != 0 || c.failed == 0 {
		return nil
	}
	msg := fmt.Sprintf("no markers shared (%d failed, %d skipped)", c.failed, c.localSkips)
	if c.lastErr != nil {
		return fmt.Errorf("%s: %w", msg, c.lastErr)
	}
	return errors.New(msg)
}

// contributionState is one run's tallies and waits, carried across its
// passes.
type contributionState struct {
	counts         contributionCounts
	rateLimitWaits int
	// errorStreak counts consecutive failures, including blocked markers.
	errorStreak int
	// Wait once before the next file, even across passes. The provider's
	// requested delay is a lower bound on the usual failure backoff.
	backoff    time.Duration
	retryAfter time.Duration
	// failing is set when the error streak, not a usage limit, stopped a pass.
	failing bool
}

// contributeCandidates runs optsFor(candidate) for every candidate next pages
// through. It reports stopped when a provider's usage limit, or a streak of
// failed files, ends the run.
func (t *ContributeMarkersTask) contributeCandidates(
	ctx context.Context,
	progress taskmanager.ProgressReporter,
	optsFor func(markers.ContributionCandidate) markers.ContributeOptions,
	next func(after *markers.ContributionCandidate) ([]markers.ContributionCandidate, error),
	state *contributionState,
) (bool, error) {
	counts := &state.counts
	var after *markers.ContributionCandidate
	for {
		candidates, err := next(after)
		if err != nil {
			return false, fmt.Errorf("load contribution candidates: %w", err)
		}
		if len(candidates) == 0 {
			return false, nil
		}
		ids := make([]int, len(candidates))
		for i, c := range candidates {
			ids[i] = c.FileID
		}
		files, err := t.files.GetByIDs(ctx, ids)
		if err != nil {
			return false, fmt.Errorf("load candidate files: %w", err)
		}
		byID := make(map[int]*models.MediaFile, len(files))
		for _, f := range files {
			byID[f.ID] = f
		}
		for i := range candidates {
			after = &candidates[i]
			file := byID[candidates[i].FileID]
			if file == nil {
				continue
			}
			if backoff := max(state.backoff, state.retryAfter); backoff > 0 {
				progress.Report(50, fmt.Sprintf("Contribution failing; waiting %s", backoff))
				if err := t.wait(ctx, backoff); err != nil {
					return false, err
				}
				state.backoff, state.retryAfter = 0, 0
			}
			// A retry after a rate limit runs every provider again; the ones
			// that already finished report skips that must not be counted twice.
			tallied := map[string]string{}
			failed := false
			for {
				outcomes, err := t.service.ContributeFile(ctx, file, optsFor(candidates[i]))
				if err != nil {
					counts.failed++
					counts.lastErr = err
					slog.WarnContext(ctx, "contribute markers: resolve failed", "component", "taskmanager",
						"file_id", file.ID, "error", err.Error())
					failed = true
					break
				}
				retryAfter, limited := state.add(outcomes, tallied)
				if !limited {
					state.rateLimitWaits = 0
					break
				}
				state.retryAfter = retryAfter
				if retryAfter <= 0 || retryAfter > contributionMaxInlineWait || state.rateLimitWaits >= contributionMaxRateLimitWaits {
					progress.Report(100, fmt.Sprintf("Contribution usage-limited; retry after %s", formatRetryAfter(retryAfter)))
					return true, nil
				}
				state.rateLimitWaits++
				progress.Report(50, fmt.Sprintf("Contribution rate-limited; waiting %s", retryAfter))
				if err := t.wait(ctx, retryAfter); err != nil {
					return false, err
				}
				state.retryAfter = 0
			}
			state.noteFile(failed, tallied)
			// Stop the pass that failed, even if this was its last file.
			if state.errorStreak > contributionMaxErrorWaits {
				progress.Report(100, fmt.Sprintf("Contribution unavailable after %d failed files in a row; the next scheduled run retries", state.errorStreak))
				state.failing = true
				return true, nil
			}
		}
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
	}
}

// noteFile updates the error streak with one file's result: failed reports
// that ContributeFile itself returned an error, and tallied holds the file's
// final status for each provider and segment. A block still counts when
// another provider answered. Otherwise any answer resets the streak and
// a skip leaves it unchanged.
func (s *contributionState) noteFile(failed bool, tallied map[string]string) {
	answered := false
	for _, status := range tallied {
		switch status {
		case markers.OutcomeStatusError:
			failed = true
		case markers.OutcomeStatusSkipped:
		default:
			answered = true
		}
	}
	switch {
	case s.retryAfter > 0 || (failed && !answered):
		s.errorStreak++
		s.backoff = contributionErrorWait(s.errorStreak)
	case answered:
		s.errorStreak = 0
	}
}

// contributionErrorWait is the wait after n failed files in a row.
func contributionErrorWait(n int) time.Duration {
	wait := contributionErrorBackoff
	for i := 1; i < n && wait < contributionMaxErrorBackoff; i++ {
		wait *= 2
	}
	return min(wait, contributionMaxErrorBackoff)
}

type contributionCounts struct {
	submitted, localSkips, conflicts, invalid, failed int
	// lastErr is the most recent failure, reported when every attempt failed.
	lastErr error
}

// The task result groups provider conflicts with local skips.
func (c contributionCounts) skipped() int { return c.localSkips + c.conflicts }

// add tallies one file's outcomes, once per provider and segment across the
// file's retries (tallied holds the status counted for each). An error
// releases its claim, so the retry submits again and its outcome replaces the
// counted failure. Return a rate limit if the caller must retry this file
// or end the run.
func (s *contributionState) add(outcomes []markers.ContributionOutcome, tallied map[string]string) (time.Duration, bool) {
	c := &s.counts
	for _, o := range outcomes {
		if o.Status == markers.OutcomeStatusRateLimited {
			if o.RetryAfter <= contributionMaxInlineWait || o.RetryAfter > contributionMaxErrorBackoff {
				return o.RetryAfter, true
			}
			// Retrying this marker can block every run at the same file.
			// Count it as failed and honor the delay before the next file.
			s.retryAfter = o.RetryAfter
			o.Status = markers.OutcomeStatusError
		}
		key := fmt.Sprintf("%s|%d", o.Provider, o.Segment)
		if prev, ok := tallied[key]; ok {
			if prev != markers.OutcomeStatusError {
				continue
			}
			c.failed--
		}
		tallied[key] = o.Status
		switch o.Status {
		case markers.OutcomeStatusSkipped:
			c.localSkips++
		case markers.OutcomeStatusConflict:
			c.conflicts++
		case markers.OutcomeStatusInvalid:
			c.invalid++
		case markers.OutcomeStatusError:
			c.failed++
			c.lastErr = fmt.Errorf("provider %s: %s", o.Provider, o.Reason)
		default:
			c.submitted++
		}
	}
	return 0, false
}

func (s *contributionState) writeResult(progress taskmanager.ProgressReporter) {
	c := s.counts
	result := map[string]int{"submitted": c.submitted, "skipped": c.skipped(), "invalid": c.invalid, "failed": c.failed}
	if s.retryAfter > 0 {
		result["retry_after_seconds"] = int(s.retryAfter.Seconds())
	}
	if data, err := json.Marshal(result); err == nil {
		progress.SetResultData(data)
	}
}

func formatRetryAfter(d time.Duration) string {
	if d <= 0 {
		return "later"
	}
	return d.String()
}
