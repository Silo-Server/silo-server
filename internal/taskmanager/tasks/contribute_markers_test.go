package tasks

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/markers"
	"github.com/Silo-Server/silo-server/internal/models"
)

type limitedMarkerRunner struct {
	ContributionCandidateSource
	retryAfter     time.Duration
	otherStatus    string
	intros         int
	attempts       []int
	queriedCredits bool
	blockCredits   bool
}

func (r *limitedMarkerRunner) AutoContributors(context.Context) ([]markers.AutoContributor, error) {
	if r.otherStatus != "" {
		return []markers.AutoContributor{{Provider: "other"}, {Provider: "limited"}}, nil
	}
	return []markers.AutoContributor{{Provider: "limited"}}, nil
}

func (r *limitedMarkerRunner) AmendContributors(context.Context) ([]markers.AmendContributor, error) {
	return nil, nil
}

func (r *limitedMarkerRunner) FailedSubmissionContributors(context.Context) ([]markers.FailedSubmissionContributor, error) {
	return nil, nil
}

func (r *limitedMarkerRunner) CandidateLocalMarkerFiles(_ context.Context, kind markers.MarkerKind, _ []markers.AutoContributor, after *markers.ContributionCandidate, _ int) ([]markers.ContributionCandidate, error) {
	if after != nil {
		return nil, nil
	}
	if kind == markers.MarkerKindIntro {
		files := make([]markers.ContributionCandidate, r.intros)
		for i := range files {
			files[i].FileID = i + 1
		}
		return files, nil
	}
	r.queriedCredits = true
	return []markers.ContributionCandidate{{FileID: r.intros + 1}}, nil
}

func (r *limitedMarkerRunner) GetByIDs(_ context.Context, ids []int) ([]*models.MediaFile, error) {
	files := make([]*models.MediaFile, len(ids))
	for i, id := range ids {
		files[i] = &models.MediaFile{ID: id}
	}
	return files, nil
}

func (r *limitedMarkerRunner) ContributeFile(_ context.Context, file *models.MediaFile, opts markers.ContributeOptions) ([]markers.ContributionOutcome, error) {
	r.attempts = append(r.attempts, file.ID)
	outcome := markers.ContributionOutcome{Provider: "limited", Segment: opts.Segments[0], Status: markers.SubmissionStatusAccepted}
	if opts.Manual {
		outcome.Provider = opts.Provider
	}
	if (outcome.Segment == markers.MarkerKindIntro || r.blockCredits) && (r.retryAfter > 2*time.Minute || len(r.attempts) == 1) {
		outcome.Status, outcome.RetryAfter = markers.OutcomeStatusRateLimited, r.retryAfter
		if r.otherStatus != "" {
			return []markers.ContributionOutcome{{Provider: "other", Segment: outcome.Segment, Status: r.otherStatus}, outcome}, nil
		}
	}
	return []markers.ContributionOutcome{outcome}, nil
}

func TestContributeMarkersRateLimits(t *testing.T) {
	for _, tc := range []struct {
		name                            string
		retryAfter                      time.Duration
		otherStatus                     string
		attempts                        []int
		wait                            time.Duration
		submitted, failed, retrySeconds int
	}{
		{"short wait retries the intro", 2 * time.Minute, "", []int{1, 1, 2}, 2 * time.Minute, 2, 0, 0},
		{"blocked intro does not hold up credits", 5 * time.Minute, "", []int{1, 2}, 5 * time.Minute, 1, 1, 0},
		{"another provider accepted the intro", 10 * time.Minute, markers.SubmissionStatusAccepted, []int{1, 2}, 10 * time.Minute, 2, 1, 0},
		{"daily limit ends the run", time.Hour, "", []int{1}, 0, 0, 0, 3600},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runner := &limitedMarkerRunner{retryAfter: tc.retryAfter, otherStatus: tc.otherStatus, intros: 1}
			task := NewContributeMarkersTask(runner, runner, runner)
			var waited time.Duration
			task.wait = func(_ context.Context, d time.Duration) error {
				if len(runner.attempts) != 1 {
					t.Fatalf("wait of %s after files %v, want a wait only after the first attempt", d, runner.attempts)
				}
				waited += d
				return nil
			}
			progress := &fakeProgress{}
			if err := task.Execute(t.Context(), progress); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(runner.attempts, tc.attempts) || waited != tc.wait {
				t.Fatalf("files %v, waited %s; want %v, %s", runner.attempts, waited, tc.attempts, tc.wait)
			}
			var counts map[string]int
			if err := json.Unmarshal(progress.resultData, &counts); err != nil {
				t.Fatal(err)
			}
			if counts["submitted"] != tc.submitted || counts["failed"] != tc.failed || counts["retry_after_seconds"] != tc.retrySeconds {
				t.Fatalf("result %v, want %d submitted, %d failed, %d seconds remaining", counts, tc.submitted, tc.failed, tc.retrySeconds)
			}
		})
	}
}

func TestContributeMarkersRepeatedBlocksStopRun(t *testing.T) {
	runner := &limitedMarkerRunner{retryAfter: 5 * time.Minute, intros: 9}
	task := NewContributeMarkersTask(runner, runner, runner)
	var waits []time.Duration
	task.wait = func(_ context.Context, d time.Duration) error {
		waits = append(waits, d)
		return nil
	}
	progress := &fakeProgress{}
	if err := task.Execute(t.Context(), progress); err == nil {
		t.Fatal("all submissions failed but the run succeeded")
	}
	if runner.queriedCredits {
		t.Fatal("started the credits pass after the last intro hit the failure limit")
	}
	checkOutstandingDelay(t, progress, 9)
	// The provider delay sets the minimum until the normal backoff exceeds it.
	want := []time.Duration{
		5 * time.Minute, 5 * time.Minute, 5 * time.Minute, 5 * time.Minute,
		8 * time.Minute, 10 * time.Minute, 10 * time.Minute, 10 * time.Minute,
	}
	if len(runner.attempts) != 9 || !slices.Equal(waits, want) {
		t.Fatalf("files %v, waits %v, want nine attempts with waits %v", runner.attempts, waits, want)
	}
}

func TestContributeMarkersLastFileBlocked(t *testing.T) {
	for _, tc := range []struct {
		name, otherStatus string
		wantFailure       bool
		skipped           int
	}{
		{"only provider", "", true, 0},
		{"already shared", markers.OutcomeStatusSkipped, true, 1},
		{"provider reported conflict", markers.OutcomeStatusConflict, false, 1},
		{"another provider accepted", markers.SubmissionStatusAccepted, false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runner := &limitedMarkerRunner{retryAfter: 5 * time.Minute, blockCredits: true, otherStatus: tc.otherStatus}
			task := NewContributeMarkersTask(runner, runner, runner)
			task.wait = func(context.Context, time.Duration) error {
				t.Fatal("waited without another file to submit")
				return nil
			}
			progress := &fakeProgress{}
			err := task.Execute(t.Context(), progress)
			if (err != nil) != tc.wantFailure {
				t.Fatalf("run error %v, want failure %t", err, tc.wantFailure)
			}
			counts := checkOutstandingDelay(t, progress, 1)
			if counts["skipped"] != tc.skipped {
				t.Fatalf("result %v, want %d skipped", counts, tc.skipped)
			}
		})
	}
}

func TestContributeMarkersCanceledWait(t *testing.T) {
	runner := &limitedMarkerRunner{retryAfter: 5 * time.Minute, intros: 1}
	task := NewContributeMarkersTask(runner, runner, runner)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	task.wait = func(ctx context.Context, _ time.Duration) error {
		cancel()
		return ctx.Err()
	}
	progress := &fakeProgress{}
	if err := task.Execute(ctx, progress); !errors.Is(err, context.Canceled) {
		t.Fatalf("run error %v, want cancellation", err)
	}
	if !slices.Equal(runner.attempts, []int{1}) {
		t.Fatalf("attempted files %v, want only the blocked intro", runner.attempts)
	}
	checkOutstandingDelay(t, progress, 1)
}

func checkOutstandingDelay(t *testing.T, progress *fakeProgress, failures int) map[string]int {
	t.Helper()
	var counts map[string]int
	if err := json.Unmarshal(progress.resultData, &counts); err != nil {
		t.Fatal(err)
	}
	if counts["failed"] != failures || counts["retry_after_seconds"] != 300 {
		t.Fatalf("result %v, want %d failed and a five-minute provider delay", counts, failures)
	}
	return counts
}

type resendingMarkerRunner struct{ limitedMarkerRunner }

func (*resendingMarkerRunner) FailedSubmissionContributors(context.Context) ([]markers.FailedSubmissionContributor, error) {
	return []markers.FailedSubmissionContributor{{Provider: "first"}, {Provider: "limited"}}, nil
}

func (*resendingMarkerRunner) CandidateFailedManualSubmissions(_ context.Context, providers []markers.FailedSubmissionContributor, after *markers.ContributionCandidate, _ int) ([]markers.ContributionCandidate, error) {
	if after != nil {
		return nil, nil
	}
	// The first provider runs out of resends. The second hits the cap on its last one.
	n := 8
	if providers[0].Provider == "limited" {
		n = 9
	}
	files := make([]markers.ContributionCandidate, n)
	for i := range files {
		files[i] = markers.ContributionCandidate{FileID: i + 1, Provider: providers[0].Provider, Segment: markers.MarkerKindIntro}
	}
	return files, nil
}

func TestContributeMarkersResendFailureStreaks(t *testing.T) {
	runner := &resendingMarkerRunner{limitedMarkerRunner{retryAfter: 5 * time.Minute}}
	task := NewContributeMarkersTask(runner, runner, runner)
	var waits []time.Duration
	task.wait = func(_ context.Context, d time.Duration) error {
		waits = append(waits, d)
		return nil
	}
	if err := task.Execute(t.Context(), &fakeProgress{}); err != nil {
		t.Fatal(err)
	}
	// Each provider gets a fresh streak, but the next submission still owes
	// the previous wait, including the automatic credit after the last resend.
	if len(waits) != 17 || waits[7] != 10*time.Minute || waits[8] != 5*time.Minute || waits[16] != 10*time.Minute {
		t.Fatalf("expected independent backoff for eight and nine resends, got %v", waits)
	}
}
