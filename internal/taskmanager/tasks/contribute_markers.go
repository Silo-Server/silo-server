package tasks

import (
	"context"
	"encoding/json"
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
	// contributionMaxInlineWait is the longest provider rate limit the task
	// sleeps through to send the same file again. After a longer one, up to
	// contributionMaxErrorBackoff, the file counts as failed and the run goes
	// on with the next: a provider can answer one marker this way every time
	// while it takes the others. A reset beyond that is a daily usage limit:
	// the run ends and the next scheduled run resumes.
	contributionMaxInlineWait = 2 * time.Minute
	// contributionMaxRateLimitWaits caps consecutive short waits so a provider
	// that keeps answering "retry shortly" cannot hold the task open forever.
	// Past it, such an answer fails the file as a longer wait does.
	contributionMaxRateLimitWaits = 20
	// contributionErrorBackoff is the wait before the next file after one
	// whose submissions all failed. It doubles for each further such file in a
	// row, up to contributionMaxErrorBackoff, so a failing provider is not sent
	// a full night's traffic. A provider that asked for a longer wait gets it.
	contributionErrorBackoff    = 30 * time.Second
	contributionMaxErrorBackoff = 10 * time.Minute
	// contributionMaxErrorWaits caps those waits: one more failed file ends
	// the run, and the next scheduled run tries again.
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
	for _, resender := range resenders {
		owedTo := []markers.FailedSubmissionContributor{resender}
		resends := func(after *markers.ContributionCandidate) ([]markers.ContributionCandidate, error) {
			return t.candidates.CandidateFailedManualSubmissions(ctx, owedTo, after, contributionCandidateBatch)
		}
		stopped, err := t.contributeCandidates(ctx, progress, resendOpts, resends, &state)
		if err != nil {
			return err
		}
		if !stopped {
			continue
		}
		if !state.failing {
			return state.counts.failedRun()
		}
		state.endFailedPass(resender.Provider)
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
	counts.write(progress, 0)
	progress.Report(100, fmt.Sprintf("Contributed %d, skipped %d, invalid %d, failed %d", counts.submitted, counts.skipped, counts.invalid, counts.failed))
	return counts.failedRun()
}

// failedRun reports a run where every attempt failed, which must not read as
// a success. Skipped (already submitted) and invalid outcomes are answers
// from the provider, so a run that saw any is not a total failure.
func (c contributionCounts) failedRun() error {
	if c.submitted != 0 || c.skipped != 0 || c.invalid != 0 || c.failed == 0 {
		return nil
	}
	if c.lastErr != nil {
		return fmt.Errorf("all %d contribution attempts failed, e.g. %w", c.failed, c.lastErr)
	}
	return fmt.Errorf("all %d contribution attempts failed", c.failed)
}

// contributionState is one run's tallies and waits, carried across its
// passes.
type contributionState struct {
	counts         contributionCounts
	rateLimitWaits int
	// errorStreak counts the files in a row whose submissions all failed.
	errorStreak int
	// holdStreaks counts, for each provider, the files in a row it answered
	// with a wait that failed them. Only another answer from that provider
	// clears it: a second provider taking the same files must not keep a run
	// going against one that refuses them all.
	holdStreaks map[string]int
	// backoffStreak is the streak behind the wait due before the next file. A
	// failed file sets it and the wait clears it, so the files a provider
	// never sees (skips) don't each wait.
	backoffStreak int
	// retryAfter is the least that wait may be, as the provider asked.
	retryAfter time.Duration
	// failing is set when a streak, not a usage limit, stopped a pass.
	failing bool
}

// tallyKey is one provider's answer for one segment of a file.
type tallyKey struct {
	provider string
	segment  markers.MarkerKind
}

// endFailedPass clears the streaks of a resend pass to provider that they
// stopped, so the next pass starts its own. A wait the provider asked for stays
// due, since the next pass may send to it too.
func (s *contributionState) endFailedPass(provider string) {
	s.failing, s.errorStreak, s.backoffStreak = false, 0, 0
	delete(s.holdStreaks, provider)
	if s.retryAfter > 0 {
		s.backoffStreak = 1
	}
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
			if state.backoffStreak > 0 {
				if state.backoffStreak > contributionMaxErrorWaits {
					counts.write(progress, 0)
					progress.Report(100, fmt.Sprintf("Contribution unavailable after %d failed files in a row; the next scheduled run retries", state.backoffStreak))
					state.failing = true
					return true, nil
				}
				backoff := max(contributionErrorWait(state.backoffStreak), state.retryAfter)
				progress.Report(50, fmt.Sprintf("Contribution failing; waiting %s", backoff))
				if err := t.wait(ctx, backoff); err != nil {
					return false, err
				}
				state.backoffStreak, state.retryAfter = 0, 0
			}
			// A retry after a rate limit runs every provider again; the ones
			// that already finished report skips that must not be counted twice.
			tallied := map[tallyKey]string{}
			failed := false
			// held is the answer whose wait failed the file, if one did.
			var held *markers.ContributionOutcome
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
				limited := counts.add(outcomes, tallied)
				if limited == nil {
					state.rateLimitWaits = 0
					break
				}
				retryAfter := limited.RetryAfter
				if retryAfter <= 0 || retryAfter > contributionMaxErrorBackoff {
					counts.write(progress, retryAfter)
					progress.Report(100, fmt.Sprintf("Contribution usage-limited; retry after %s", formatRetryAfter(retryAfter)))
					return true, nil
				}
				if retryAfter > contributionMaxInlineWait || state.rateLimitWaits >= contributionMaxRateLimitWaits {
					held = limited
					failure := *limited
					failure.Status = markers.OutcomeStatusError
					counts.add([]markers.ContributionOutcome{failure}, tallied)
					break
				}
				state.rateLimitWaits++
				progress.Report(50, fmt.Sprintf("Contribution rate-limited; waiting %s", retryAfter))
				if err := t.wait(ctx, retryAfter); err != nil {
					return false, err
				}
			}
			state.noteFile(failed, held, tallied)
		}
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
	}
}

// noteFile updates the streaks with one file's result: failed reports that
// ContributeFile itself returned an error, held is the answer whose wait failed
// the file (nil for none), and tallied holds the file's final status for each
// provider and segment. A file with an error and no provider answer extends the
// error streak and makes a wait due before the next file. Any answer, a refusal
// included, shows the provider is up and resets it. A skip never reached a
// provider and leaves it as it is. A held file extends its provider's own
// streak and makes the wait due whatever another provider answered.
func (s *contributionState) noteFile(failed bool, held *markers.ContributionOutcome, tallied map[tallyKey]string) {
	answered := false
	for key, status := range tallied {
		switch status {
		case markers.OutcomeStatusError:
			failed = true
		case markers.OutcomeStatusSkipped:
		default:
			answered = true
			delete(s.holdStreaks, key.provider)
		}
	}
	switch {
	case answered:
		s.errorStreak = 0
	case failed:
		s.errorStreak++
		s.backoffStreak = s.errorStreak
	}
	if held != nil {
		if s.holdStreaks == nil {
			s.holdStreaks = map[string]int{}
		}
		s.holdStreaks[held.Provider]++
		s.backoffStreak = max(s.errorStreak, s.holdStreaks[held.Provider])
		s.retryAfter = held.RetryAfter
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
	submitted, skipped, invalid, failed int
	// lastErr is the most recent failure, reported when every attempt failed.
	lastErr error
}

// add tallies one file's outcomes, once per provider and segment across the
// file's retries (tallied holds the status counted for each). An error
// releases its claim, so the retry submits again and its outcome replaces the
// counted failure. A rate-limited outcome ends the file's attempt and is
// returned uncounted, so the caller can wait, go on, or stop.
func (c *contributionCounts) add(outcomes []markers.ContributionOutcome, tallied map[tallyKey]string) *markers.ContributionOutcome {
	for _, o := range outcomes {
		if o.Status == markers.OutcomeStatusRateLimited {
			return &o
		}
		key := tallyKey{provider: o.Provider, segment: o.Segment}
		if prev, ok := tallied[key]; ok {
			if prev != markers.OutcomeStatusError {
				continue
			}
			c.failed--
		}
		tallied[key] = o.Status
		switch o.Status {
		case markers.OutcomeStatusSkipped, markers.OutcomeStatusConflict:
			c.skipped++
		case markers.OutcomeStatusInvalid:
			c.invalid++
		case markers.OutcomeStatusError:
			c.failed++
			c.lastErr = fmt.Errorf("provider %s: %s", o.Provider, o.Reason)
		default:
			c.submitted++
		}
	}
	return nil
}

func (c contributionCounts) write(progress taskmanager.ProgressReporter, retryAfter time.Duration) {
	writeContributionTaskResult(progress, c.submitted, c.skipped, c.invalid, c.failed, retryAfter)
}

func writeContributionTaskResult(progress taskmanager.ProgressReporter, submitted, skipped, invalid, failed int, retryAfter time.Duration) {
	result := map[string]int{"submitted": submitted, "skipped": skipped, "invalid": invalid, "failed": failed}
	if retryAfter > 0 {
		result["retry_after_seconds"] = int(retryAfter.Seconds())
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
