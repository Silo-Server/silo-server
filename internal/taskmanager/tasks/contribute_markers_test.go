package tasks

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/markers"
	"github.com/Silo-Server/silo-server/internal/models"
)

type limitedMarkerRunner struct {
	ContributionCandidateSource
	retryAfter time.Duration
	mixed      bool
	intros     int
	attempts   []int
}

func (r *limitedMarkerRunner) AutoContributors(context.Context) ([]markers.AutoContributor, error) {
	if r.mixed {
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
	if outcome.Segment == markers.MarkerKindIntro && (r.retryAfter > 2*time.Minute || len(r.attempts) == 1) {
		outcome.Status, outcome.RetryAfter = markers.OutcomeStatusRateLimited, r.retryAfter
		if r.mixed {
			return []markers.ContributionOutcome{{Provider: "other", Segment: outcome.Segment, Status: markers.SubmissionStatusAccepted}, outcome}, nil
		}
	}
	return []markers.ContributionOutcome{outcome}, nil
}

func TestContributeMarkersRateLimits(t *testing.T) {
	for _, tc := range []struct {
		name                            string
		retryAfter                      time.Duration
		mixed                           bool
		attempts                        []int
		wait                            time.Duration
		submitted, failed, retrySeconds int
	}{
		{"short wait retries the intro", 2 * time.Minute, false, []int{1, 1, 2}, 2 * time.Minute, 2, 0, 0},
		{"blocked intro does not hold up credits", 5 * time.Minute, false, []int{1, 2}, 5 * time.Minute, 1, 1, 0},
		{"another provider accepted the intro", 10 * time.Minute, true, []int{1, 2}, 10 * time.Minute, 2, 1, 0},
		{"daily limit ends the run", time.Hour, false, []int{1}, 0, 0, 0, 3600},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runner := &limitedMarkerRunner{retryAfter: tc.retryAfter, mixed: tc.mixed, intros: 1}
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
	runner := &limitedMarkerRunner{retryAfter: 5 * time.Minute, intros: 10}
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
	// The provider delay sets the minimum until the normal backoff exceeds it.
	want := []time.Duration{
		5 * time.Minute, 5 * time.Minute, 5 * time.Minute, 5 * time.Minute,
		8 * time.Minute, 10 * time.Minute, 10 * time.Minute, 10 * time.Minute,
	}
	if len(runner.attempts) != 9 || !slices.Equal(waits, want) {
		t.Fatalf("files %v, waits %v, want nine attempts with waits %v", runner.attempts, waits, want)
	}
}
