package ai

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"

	"github.com/Silo-Server/silo-server/internal/ai/jobrunner"
	"github.com/Silo-Server/silo-server/internal/models"
)

type cancelRepository struct {
	JobRepository
	job         *Job
	failure     error
	attempts    int
	transitions int
}

func (r *cancelRepository) GetJob(context.Context, int64) (*Job, error) {
	return r.job, nil
}

func (r *cancelRepository) FailJob(_ context.Context, id int64, status JobStatus, _ string) error {
	if id != r.job.ID || status != JobStatusCancelled {
		panic("unexpected cancellation transition")
	}
	r.attempts++
	if r.job.Status.Terminal() {
		return nil
	}
	r.transitions++
	if r.failure == nil {
		r.job.Status = status
	}
	return r.failure
}

func (r *cancelRepository) UpdateProgress(context.Context, int64, JobStatus, float64, string) error {
	if r.job.Status.Terminal() {
		return jobrunner.ErrJobTerminal
	}
	return nil
}

func TestCancelPersistsBeforeStoppingLocalWork(t *testing.T) {
	writeFailure := errors.New("database reply lost")
	for _, failure := range []error{nil, writeFailure} {
		name := "confirmed"
		if failure != nil {
			name = "uncertain"
		}
		t.Run(name, func(t *testing.T) {
			repo := &cancelRepository{JobRepository: &recordingRepo{}, job: &Job{ID: 42, Status: JobStatusRunning}, failure: failure}
			runner := jobrunner.New(t.Context(), nil, repo, "subtitle test", nil)
			started := make(chan struct{})
			stopped := make(chan int, 1)
			runner.Dispatch(42, func(ctx context.Context) {
				close(started)
				<-ctx.Done()
				// Context cancellation synchronizes the preceding DB attempt.
				stopped <- repo.transitions
			}, nil)
			<-started
			svc := &Service{repo: repo, runner: runner}
			if err := svc.Cancel(t.Context(), 42); !errors.Is(err, failure) {
				t.Fatalf("Cancel error = %v, want %v", err, failure)
			}
			if transitions := <-stopped; transitions != 1 {
				t.Fatalf("local worker stopped after %d terminal transitions, want 1", transitions)
			}
		})
	}
}

func TestCancelWithoutLocalWorkAndTerminalReplay(t *testing.T) {
	for _, status := range []JobStatus{JobStatusPending, JobStatusRunning, JobStatusCompleted, JobStatusCancelled, JobStatusFailed} {
		t.Run(string(status), func(t *testing.T) {
			repo := &cancelRepository{JobRepository: &recordingRepo{}, job: &Job{ID: 42, Status: status}}
			svc := &Service{repo: repo, runner: jobrunner.New(t.Context(), nil, repo, "subtitle test", nil)}
			if err := svc.Cancel(t.Context(), 42); err != nil {
				t.Fatal(err)
			}
			want := 1
			if status.Terminal() {
				want = 0
			}
			if repo.attempts != want {
				t.Fatalf("terminal writes = %d, want %d", repo.attempts, want)
			}
		})
	}
}

// A local cancel interrupts the semaphore wait. A remote cancellation
// can be discovered when the owner gets a slot before its next heartbeat.
func TestCancelBeforeSubtitleJobStarts(t *testing.T) {
	for _, origin := range []string{"local", "remote"} {
		t.Run(origin, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				job := &Job{ID: 42, Kind: JobKindTranscribe, Status: JobStatusPending, SessionID: "session"}
				repo := &cancelRepository{JobRepository: &recordingRepo{}, job: job}
				sem := jobrunner.NewSemaphore(1)
				sem <- struct{}{}
				provider := &chunkedTranscriber{}
				store := &recordingSubtitleStore{}
				notifier := &recordingNotifier{}
				files := singleFileResolver{&models.MediaFile{FilePath: "movie.mkv", AudioTracks: []models.AudioTrack{{}}}}
				owner := NewService(t.Context(), Config{}, repo, nil, provider, store, nil, files, notifier, "", nil, sem)
				admin := owner
				if origin == "remote" {
					admin = &Service{repo: repo, runner: jobrunner.New(t.Context(), nil, repo, "subtitle test", nil)}
				}
				owner.dispatch(*job, nil)
				synctest.Wait()
				if err := admin.Cancel(t.Context(), job.ID); err != nil {
					t.Fatal(err)
				}
				synctest.Wait()
				<-sem
				synctest.Wait()
				if provider.lastReq.FilePath != "" || len(store.stored) != 0 || len(sem) != 0 || repo.transitions != 1 {
					t.Fatalf("provider file %q, %d writes, %d slots held, %d terminal transitions", provider.lastReq.FilePath, len(store.stored), len(sem), repo.transitions)
				}
				if len(notifier.events) != 1 || notifier.events[0].kind != "failed" || notifier.events[0].message != failureCancelled {
					t.Fatalf("expected one cancellation notice, got %+v", notifier.events)
				}
			})
		})
	}
}

type failedStartRepo struct{ *recordingRepo }

func (*failedStartRepo) UpdateProgress(context.Context, int64, JobStatus, float64, string) error {
	return errors.New("database unavailable")
}

func TestUnconfirmedSubtitleJobStart(t *testing.T) {
	repo := &recordingRepo{}
	provider := &chunkedTranscriber{}
	svc := newRunTranscribeService(repo, nil, provider, &recordingSubtitleStore{}, nil, Config{})
	svc.repo = &failedStartRepo{repo}
	svc.run(t.Context(), &Job{ID: 42, Kind: JobKindTranscribe})
	if provider.lastReq.FilePath != "" || len(repo.failures) != 1 || repo.failures[0].status != JobStatusFailed {
		t.Fatalf("unconfirmed start: provider file %q, failures %v", provider.lastReq.FilePath, repo.failures)
	}
}
