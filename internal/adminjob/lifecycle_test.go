package adminjob

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

func lifecycleRepo(t *testing.T) *Repository {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	pool, err := pgxpool.New(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return NewRepository(pool)
}

func lifecycleUser(t *testing.T, r *Repository, label string) int {
	t.Helper()
	username := fmt.Sprintf("%s-%d", label, time.Now().UnixNano())
	var userID int
	if err := r.pool.QueryRow(t.Context(), `
		INSERT INTO users (username, email, password_hash, role, enabled)
		VALUES ($1, $2, 'test', 'admin', true)
		RETURNING id`, username, username+"@example.invalid").Scan(&userID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = r.pool.Exec(context.Background(), "DELETE FROM users WHERE id=$1", userID) })
	return userID
}

type queuedCancellationStorageTransition struct {
	canceled chan StorageTransitionRequest
	err      error
}

func (e queuedCancellationStorageTransition) ExecuteStorageTransition(context.Context, StorageTransitionRequest, func(StorageTransitionProgress)) (any, error) {
	return nil, errors.New("queued transition must not execute")
}

func (e queuedCancellationStorageTransition) CancelStorageTransition(_ context.Context, req StorageTransitionRequest) error {
	e.canceled <- req
	return e.err
}

func TestQueuedStorageTransitionCancellationReleasesStage(t *testing.T) {
	r := lifecycleRepo(t)
	createdByUserID := lifecycleUser(t, r, "queued-storage-cancellation")
	req := StorageTransitionRequest{TransitionID: "queued-stage", Policy: "migrate_all"}
	job, err := r.Create(t.Context(), CreateJobInput{JobType: JobTypeStorageTransition, CreatedByUserID: createdByUserID, RequestPayload: req})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = r.pool.Exec(context.Background(), "DELETE FROM admin_jobs WHERE id=$1", job.ID) })
	if _, err := r.RequestCancellation(t.Context(), job.ID); err != nil {
		t.Fatal(err)
	}
	executor := queuedCancellationStorageTransition{canceled: make(chan StorageTransitionRequest, 1)}
	worker := NewRunner(NewRepository(r.pool), nil, nil, nil, nil, nil, nil, nil, nil)
	worker.SetStorageTransitionExecutor(executor)
	worker.runNext()
	select {
	case got := <-executor.canceled:
		if got.TransitionID != req.TransitionID {
			t.Fatalf("canceled transition = %#v", got)
		}
	default:
		t.Fatal("queued cancellation was not forwarded to storage transition state")
	}
	terminal, err := r.GetByID(t.Context(), job.ID)
	if err != nil || terminal.Status != StatusCancelled {
		t.Fatalf("queued cancellation %v %+v", err, terminal)
	}
}

func TestQueuedStorageTransitionCancellationWaitsForStageRelease(t *testing.T) {
	r := lifecycleRepo(t)
	createdByUserID := lifecycleUser(t, r, "queued-storage-release-failure")
	req := StorageTransitionRequest{TransitionID: "queued-stage-release-failure", Policy: "migrate_all"}
	job, err := r.Create(t.Context(), CreateJobInput{JobType: JobTypeStorageTransition, CreatedByUserID: createdByUserID, RequestPayload: req})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = r.pool.Exec(context.Background(), "DELETE FROM admin_jobs WHERE id=$1", job.ID) })
	if _, err := r.RequestCancellation(t.Context(), job.ID); err != nil {
		t.Fatal(err)
	}
	executor := queuedCancellationStorageTransition{canceled: make(chan StorageTransitionRequest, 1), err: errors.New("settings unavailable")}
	worker := NewRunner(NewRepository(r.pool), nil, nil, nil, nil, nil, nil, nil, nil)
	worker.SetStorageTransitionExecutor(executor)
	worker.runNext()

	pending, err := r.GetByID(t.Context(), job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if pending.Status == StatusCancelled || !pending.CancelRequested {
		t.Fatalf("queued cancellation after release failure = status %q cancel_requested=%v", pending.Status, pending.CancelRequested)
	}
}

func TestQueuedCancellationAfterStorageCommitWaitsForRestart(t *testing.T) {
	r := lifecycleRepo(t)
	userID := lifecycleUser(t, r, "committed-queued-cancellation")
	job, err := r.Create(t.Context(), CreateJobInput{
		JobType: JobTypeStorageTransition, CreatedByUserID: userID,
		RequestPayload: StorageTransitionRequest{TransitionID: "committed-queued", Policy: "migrate_all"},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = r.pool.Exec(context.Background(), "DELETE FROM admin_jobs WHERE id=$1", job.ID) })
	if _, err := r.RequestCancellation(t.Context(), job.ID); err != nil {
		t.Fatal(err)
	}
	worker := NewRunner(NewRepository(r.pool), nil, nil, nil, nil, nil, nil, nil, nil)
	worker.heartbeatInterval = 10 * time.Millisecond
	t.Cleanup(worker.Stop)
	worker.SetStorageTransitionExecutor(queuedCancellationStorageTransition{canceled: make(chan StorageTransitionRequest, 1), err: ErrStorageTransitionAlreadyCommitted})
	worker.runNext()
	current, err := r.GetByID(t.Context(), job.ID)
	if err != nil {
		t.Fatal(err)
	}
	var result StorageTransitionReceipt
	if err := json.Unmarshal(current.ResultPayload, &result); err != nil {
		t.Fatal(err)
	}
	if current.Status != StatusRunning || result.Phase != "restart_pending" || result.ClaimGeneration != current.ClaimGeneration || !result.RestartRequired || !result.ManualRestartRequired || !strings.Contains(current.Message, "restart Silo manually") {
		t.Fatalf("committed cancellation receipt status=%q result=%s message=%q", current.Status, current.ResultPayload, current.Message)
	}
}

// A job that kills its server leaves a stale running row each time. Recovery
// retries it a bounded number of times, then fails it so that it cannot take
// the server down forever. Jobs whose claims do not count lost workers, or that
// only need their cancellation recorded, are still requeued.
func TestStaleRecoveryStopsAJobThatKeepsLosingItsWorkerDB(t *testing.T) {
	r := lifecycleRepo(t)
	userID := lifecycleUser(t, r, "stale-recovery-limit")
	runner := NewRunner(NewRepository(r.pool), nil, nil, nil, nil, nil, nil, nil, nil)
	create := func(jobType string) string {
		t.Helper()
		job, err := r.Create(t.Context(), CreateJobInput{JobType: jobType, CreatedByUserID: userID})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = r.pool.Exec(context.Background(), "DELETE FROM admin_jobs WHERE id=$1", job.ID) })
		return job.ID
	}
	// loseWorker ages the running job's heartbeat, runs recovery and returns
	// the resulting status.
	loseWorker := func(id string) string {
		t.Helper()
		if _, err := r.pool.Exec(t.Context(), `UPDATE admin_jobs SET heartbeat_at = NOW() - INTERVAL '1 hour' WHERE id = $1`, id); err != nil {
			t.Fatal(err)
		}
		runner.requeueStaleJobs()
		job, err := r.GetByID(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		return job.Status
	}

	id := create(JobTypeCatalogImport)
	for claim := 1; claim <= maxStaleClaims; claim++ {
		job, err := r.ClaimNextQueued(t.Context(), JobTypeCatalogImport)
		if err != nil || job == nil || job.ID != id {
			t.Fatalf("claim %d = %+v, %v", claim, job, err)
		}
		runner.requeueStaleJobs()
		if job, err = r.GetByID(t.Context(), id); err != nil || job.Status != StatusRunning {
			t.Fatalf("claim %d with a fresh heartbeat = %+v, %v; want still running", claim, job, err)
		}
		want := StatusQueued
		if claim == maxStaleClaims {
			want = StatusFailed
			// A job that turns stale just after recovery checked the limit
			// must not get another claim.
			if _, err := r.pool.Exec(t.Context(), `UPDATE admin_jobs SET heartbeat_at = NOW() - INTERVAL '1 hour' WHERE id = $1`, id); err != nil {
				t.Fatal(err)
			}
			if _, err := r.RequeueStaleRunning(t.Context(), runner.staleAfter); err != nil {
				t.Fatal(err)
			}
			if job, err = r.GetByID(t.Context(), id); err != nil || job.Status != StatusRunning {
				t.Fatalf("job at its claim limit after requeueing = %+v, %v; want left for the limit check", job, err)
			}
		}
		if got := loseWorker(id); got != want {
			t.Fatalf("status after losing worker %d = %q, want %q", claim, got, want)
		}
	}

	for _, tc := range []struct {
		jobType         string
		cancelRequested bool
	}{
		{JobTypeStorageTransition, false},
		{JobTypeImageCacheCleanup, false},
		{JobTypeLibraryRefresh, true},
	} {
		id := create(tc.jobType)
		if _, err := r.pool.Exec(t.Context(), `UPDATE admin_jobs SET status = 'running', claim_generation = $2, cancel_requested = $3 WHERE id = $1`,
			id, maxStaleClaims, tc.cancelRequested); err != nil {
			t.Fatal(err)
		}
		if got := loseWorker(id); got != StatusQueued {
			t.Errorf("stale %s = %q, want requeued", tc.jobType, got)
		}
	}
}

// untilCanceledRefresh fails its job as recovery does once it is running, then
// reports whether the runner stopped it.
type untilCanceledRefresh struct {
	fail    func() error
	stopped chan bool
}

func (e untilCanceledRefresh) Execute(ctx context.Context, _ LibraryRefreshRequest, _ func(int, int, string)) (*LibraryRefreshResult, error) {
	if err := e.fail(); err != nil {
		return nil, err
	}
	select {
	case <-ctx.Done():
		e.stopped <- true
		return nil, ctx.Err()
	case <-time.After(10 * time.Second):
		e.stopped <- false
		return nil, errors.New("not stopped")
	}
}

// Recovery fails a job at its claim limit without a later claim, so a refresh
// whose server only lost the database must notice the failure itself.
func TestLibraryRefreshStopsOnceRecoveryFailedItsJobDB(t *testing.T) {
	r := lifecycleRepo(t)
	job, err := r.Create(t.Context(), CreateJobInput{JobType: JobTypeLibraryRefresh, CreatedByUserID: lifecycleUser(t, r, "refresh-failed-by-recovery"),
		RequestPayload: LibraryRefreshRequest{LibraryID: 1}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = r.pool.Exec(context.Background(), "DELETE FROM admin_jobs WHERE id=$1", job.ID) })
	executor := untilCanceledRefresh{stopped: make(chan bool, 1), fail: func() error {
		_, err := r.pool.Exec(t.Context(), `UPDATE admin_jobs SET status = 'failed' WHERE id = $1`, job.ID)
		return err
	}}
	runner := NewRunner(NewRepository(r.pool), nil, nil, nil, executor, nil, nil, nil, nil)
	runner.heartbeatInterval = 10 * time.Millisecond
	runner.runNext()
	select {
	case stopped := <-executor.stopped:
		if !stopped {
			t.Fatal("the refresh kept running after recovery failed its job")
		}
	default:
		t.Fatal("the refresh did not run")
	}
	if current, err := r.GetByID(t.Context(), job.ID); err != nil || current.Status != StatusFailed {
		t.Fatalf("job = %+v, %v; want still failed", current, err)
	}
}
