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
	// the provider gets nothing more until the next scheduled run.
	contributionMaxInlineWait = 2 * time.Minute
	// contributionMaxRateLimitWaits caps a provider's short waits in a row, so
	// one that keeps answering "retry shortly" cannot hold the task open
	// forever. Past it, such an answer fails the file as a longer wait does,
	// and until the provider takes or refuses a marker, each further file gets
	// one short wait.
	contributionMaxRateLimitWaits = 20
	// contributionErrorBackoff is the wait before the next file after one
	// whose submissions all failed. It doubles for each further such file in a
	// row, up to contributionMaxErrorBackoff, so a failing provider is not sent
	// a full night's traffic. A provider that asked for a longer wait gets it.
	contributionErrorBackoff    = 30 * time.Second
	contributionMaxErrorBackoff = 10 * time.Minute
	// contributionMaxErrorStreak is how many files in a row may fail at a
	// provider before it gets nothing more until the next scheduled run.
	contributionMaxErrorStreak = 9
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

	// Each provider gets its own passes, one provider after the other, so
	// neither a limit nor a failure at one costs another its markers.
	var order []string
	passes := map[string][]contributionPass{}
	addPass := func(provider string, pass contributionPass) {
		if len(passes[provider]) == 0 {
			order = append(order, provider)
		}
		passes[provider] = append(passes[provider], pass)
	}
	// Manual markers first: there are fewer of them, and a backlog of local
	// markers must not hold them back when a provider's daily limit ends its
	// passes. A provider that supports amend takes a correction of its earlier
	// submission; one that does not takes the marker again under its own claim.
	for _, p := range amenders {
		addPass(p.Provider, contributionPass{
			next: func(after *markers.ContributionCandidate) ([]markers.ContributionCandidate, error) {
				return t.candidates.CandidateManualCorrections(ctx, []markers.AmendContributor{p}, after, contributionCandidateBatch)
			},
			opts: func(c markers.ContributionCandidate) markers.ContributeOptions {
				return markers.ContributeOptions{Corrections: true, Provider: p.Provider, Segments: []markers.MarkerKind{c.Segment}}
			},
		})
	}
	// A resend carries the kind the candidate query named, so a provider is
	// never sent a kind it already holds.
	for _, p := range resenders {
		addPass(p.Provider, contributionPass{
			next: func(after *markers.ContributionCandidate) ([]markers.ContributionCandidate, error) {
				return t.candidates.CandidateFailedManualSubmissions(ctx, []markers.FailedSubmissionContributor{p}, after, contributionCandidateBatch)
			},
			opts: func(c markers.ContributionCandidate) markers.ContributeOptions {
				return markers.ContributeOptions{Manual: true, Provider: p.Provider, Segments: []markers.MarkerKind{c.Segment}}
			},
		})
	}
	// One pass per kind, intros first, so a pass asks each file for the one
	// segment it was selected for.
	for _, p := range providers {
		for _, kind := range markers.AutoContributedKinds() {
			addPass(p.Provider, contributionPass{
				next: func(after *markers.ContributionCandidate) ([]markers.ContributionCandidate, error) {
					return t.candidates.CandidateLocalMarkerFiles(ctx, kind, []markers.AutoContributor{p}, after, contributionCandidateBatch)
				},
				opts: func(markers.ContributionCandidate) markers.ContributeOptions {
					return markers.ContributeOptions{Segments: []markers.MarkerKind{kind}, Auto: true, Provider: p.Provider}
				},
			})
		}
	}

	var counts contributionCounts
	for _, provider := range order {
		state := contributionState{counts: &counts}
		for i, pass := range passes[provider] {
			// Each later pass has one failure of the streak kept for it, so
			// refused manual markers can't use up the detected ones' turn.
			maxStreak := contributionMaxErrorStreak - (len(passes[provider]) - 1 - i)
			limited, err := t.contributeCandidates(ctx, progress, pass, maxStreak, &state)
			if err != nil {
				return err
			}
			if limited {
				break
			}
		}
	}

	counts.write(progress)
	if counts.usageLimited {
		progress.Report(100, fmt.Sprintf("Contribution usage-limited; retry after %s", formatRetryAfter(counts.retryAfter)))
	} else {
		progress.Report(100, fmt.Sprintf("Contributed %d, skipped %d, invalid %d, failed %d", counts.submitted, counts.skipped, counts.invalid, counts.failed))
	}
	// A run that a usage limit or a streak of failed files cut short is still a
	// failure if nothing went through.
	return counts.failedRun()
}

// contributionPass is one kind of marker a provider is offered in a run: the
// query that pages through the candidates, and what to send for each.
type contributionPass struct {
	next func(after *markers.ContributionCandidate) ([]markers.ContributionCandidate, error)
	opts func(markers.ContributionCandidate) markers.ContributeOptions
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

// contributionState is one provider's streaks and waits, carried across its
// passes, with the run's tallies.
type contributionState struct {
	counts *contributionCounts
	// rateLimitWaits counts the short waits since the provider last took or
	// refused a marker.
	rateLimitWaits int
	// errorStreak counts the files in a row whose submissions all failed.
	errorStreak int
	// backoffDue is set by a failed file and cleared by the wait before the
	// next one, so the files the provider never sees (skips) don't each wait.
	backoffDue bool
	// retryAfter is the least that wait may be, as the provider asked.
	retryAfter time.Duration
}

// contributeCandidates offers one provider every candidate pass pages through,
// until maxStreak files in a row have failed. It reports limited when the
// provider's usage limit ends its passes.
func (t *ContributeMarkersTask) contributeCandidates(
	ctx context.Context,
	progress taskmanager.ProgressReporter,
	pass contributionPass,
	maxStreak int,
	state *contributionState,
) (bool, error) {
	counts := state.counts
	// A failed marker moves to the end of its query, so a later page returns it
	// again. It waits for the next run.
	type offer struct {
		fileID  int
		segment markers.MarkerKind
	}
	offered := map[offer]bool{}
	var after *markers.ContributionCandidate
	for {
		candidates, err := pass.next(after)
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
			key := offer{fileID: candidates[i].FileID, segment: candidates[i].Segment}
			if file == nil || offered[key] {
				continue
			}
			if state.errorStreak >= maxStreak {
				return false, nil
			}
			if state.backoffDue {
				backoff := max(contributionErrorWait(state.errorStreak), state.retryAfter)
				progress.Report(50, fmt.Sprintf("Contribution failing; waiting %s", backoff))
				if err := t.wait(ctx, backoff); err != nil {
					return false, err
				}
				state.backoffDue, state.retryAfter = false, 0
			}
			offered[key] = true
			// A retry after a rate limit runs every segment again; the ones
			// that already finished report skips that must not be counted twice.
			tallied := map[string]string{}
			failed, held := false, false
			for {
				outcomes, err := t.service.ContributeFile(ctx, file, pass.opts(candidates[i]))
				if err != nil {
					counts.failed++
					counts.lastErr = err
					slog.WarnContext(ctx, "contribute markers: resolve failed", "component", "taskmanager",
						"file_id", file.ID, "error", err.Error())
					failed = true
					break
				}
				limit := counts.add(outcomes, tallied)
				if limit == nil {
					break
				}
				retryAfter := limit.RetryAfter
				if retryAfter <= 0 || retryAfter > contributionMaxErrorBackoff {
					counts.usageLimited = true
					counts.retryAfter = max(counts.retryAfter, retryAfter)
					return true, nil
				}
				if retryAfter > contributionMaxInlineWait || state.rateLimitWaits >= contributionMaxRateLimitWaits {
					held = true
					state.retryAfter = retryAfter
					state.rateLimitWaits = min(state.rateLimitWaits, contributionMaxRateLimitWaits-1)
					failure := *limit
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
// ContributeFile itself returned an error, held that a wait the provider asked
// for failed the file, and tallied holds the file's final status for each
// provider and segment. A file with an error and no provider answer extends the
// streak and makes a wait due before the next file. Any answer, a refusal
// included, shows the provider is up and resets it. A skip never reached a
// provider and leaves it as it is. A held file makes the wait due even if the
// provider answered for another segment of it.
func (s *contributionState) noteFile(failed, held bool, tallied map[string]string) {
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
	if answered {
		s.errorStreak, s.rateLimitWaits = 0, 0
	}
	if held || (failed && !answered) {
		s.errorStreak++
		s.backoffDue = true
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
	// usageLimited is set when a provider's usage limit cut its passes short,
	// and retryAfter is the longest reset such a provider named.
	usageLimited bool
	retryAfter   time.Duration
}

// add tallies one file's outcomes, once per provider and segment across the
// file's retries (tallied holds the status counted for each). An error
// releases its claim, so the retry submits again and its outcome replaces the
// counted failure. A rate-limited outcome ends the file's attempt and is
// returned uncounted, so the caller can wait, go on, or stop.
func (c *contributionCounts) add(outcomes []markers.ContributionOutcome, tallied map[string]string) *markers.ContributionOutcome {
	for _, o := range outcomes {
		if o.Status == markers.OutcomeStatusRateLimited {
			return &o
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

func (c contributionCounts) write(progress taskmanager.ProgressReporter) {
	writeContributionTaskResult(progress, c.submitted, c.skipped, c.invalid, c.failed, c.retryAfter)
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
