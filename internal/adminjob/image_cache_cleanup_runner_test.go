package adminjob

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/blobstore"
	"github.com/Silo-Server/silo-server/internal/models"
)

func queueImageCacheCleanupJob(t *testing.T, r *Repository, prefixes []string) *models.AdminJob {
	t.Helper()
	job, err := r.Create(t.Context(), CreateJobInput{
		JobType:         JobTypeImageCacheCleanup,
		CreatedByUserID: lifecycleUser(t, r, "image-cache-cleanup"),
		RequestPayload:  ImageCacheCleanupRequest{LibraryID: 1, LibraryName: "Books", Prefixes: prefixes},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = r.pool.Exec(context.Background(), "DELETE FROM admin_jobs WHERE id=$1", job.ID) })
	return job
}

func imageCacheCleanupRunner(r *Repository, store blobstore.Store, slice time.Duration) *Runner {
	runner := NewRunner(NewRepository(r.pool), nil, nil, nil, nil, nil, NewImageCacheCleanupExecutor(store), nil, nil)
	runner.imageCacheCleanupSlice = slice
	return runner
}

func imageCacheCleanupResultOf(t *testing.T, job *models.AdminJob) ImageCacheCleanupResult {
	t.Helper()
	var result ImageCacheCleanupResult
	if err := json.Unmarshal(job.ResultPayload, &result); err != nil {
		t.Fatalf("result payload %s: %v", job.ResultPayload, err)
	}
	return result
}

func stallUntilDone(ctx context.Context) (int, error) {
	<-ctx.Done()
	return 0, ctx.Err()
}

// A worker that stopped heartbeating partway through a large library leaves
// its progress on the row. Stale recovery requeues the job, and the next claim
// finishes the library from that position instead of starting over.
func TestRequeuedImageCacheCleanupFinishesALargeLibrary(t *testing.T) {
	const total, recorded = 189_821, 100_000
	r := lifecycleRepo(t)
	prefixes := cleanupPrefixes(total)
	job := queueImageCacheCleanupJob(t, r, prefixes)
	claimed, err := r.ClaimNextQueued(t.Context(), JobTypeImageCacheCleanup)
	if err != nil || claimed == nil || claimed.ID != job.ID {
		t.Fatalf("claim %v %+v", err, claimed)
	}
	earlier := ImageCacheCleanupResult{LibraryID: 1, LibraryName: "Books", DeletedPrefixes: recorded, DeletedS3Objects: recorded}
	if err := r.withClaim(claimed).UpdateProgressResult(t.Context(), job.ID, recorded, total, "Cleaning cached images", earlier); err != nil {
		t.Fatal(err)
	}
	if requeued, err := r.RequeueStaleRunning(t.Context(), 0); err != nil || requeued == 0 {
		t.Fatalf("stale requeue %d %v", requeued, err)
	}

	store := &cleanupStore{}
	runner := imageCacheCleanupRunner(r, store, time.Second)
	var current *models.AdminJob
	for claims := 0; claims < 100; claims++ {
		runner.runNext()
		if current, err = r.GetByID(t.Context(), job.ID); err != nil {
			t.Fatal(err)
		}
		if current.Status != StatusQueued {
			break
		}
	}
	if current.Status != StatusCompleted || current.ProgressCurrent != total {
		t.Fatalf("status=%s progress=%d/%d, want completed %d/%d", current.Status, current.ProgressCurrent, current.ProgressTotal, total, total)
	}
	if got := imageCacheCleanupResultOf(t, current); got.DeletedPrefixes != total || got.DeletedS3Objects != total {
		t.Fatalf("final result %+v, want %d prefixes and objects across all claims", got, total)
	}
	calls := store.attempted()
	if len(calls) == 0 || calls[0] != prefixes[recorded] {
		t.Fatalf("resumed at %v, want %s", calls[:min(len(calls), 1)], prefixes[recorded])
	}
	seen := make(map[string]bool, len(calls))
	for _, prefix := range calls {
		seen[prefix] = true
	}
	for i, prefix := range prefixes {
		if seen[prefix] != (i >= recorded) {
			t.Fatalf("prefix %d attempted=%v, want %v", i, seen[prefix], i >= recorded)
		}
	}
}

type finishingRefresh struct{ started chan struct{} }

func (e finishingRefresh) Execute(ctx context.Context, _ LibraryRefreshRequest, _ func(int, int, string)) (*LibraryRefreshResult, error) {
	close(e.started)
	<-ctx.Done()
	return &LibraryRefreshResult{LibraryID: 1}, nil
}

// An executor can finish after its context has ended. Its outcome must still
// be recorded: a write through the ended context fails, leaves the row
// running, and stale recovery would run the job again.
func TestJobOutcomeIsRecordedAfterItsContextEnds(t *testing.T) {
	r := lifecycleRepo(t)
	job, err := r.Create(t.Context(), CreateJobInput{
		JobType:         JobTypeLibraryRefresh,
		CreatedByUserID: lifecycleUser(t, r, "outcome-after-context"),
		RequestPayload:  LibraryRefreshRequest{LibraryID: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = r.pool.Exec(context.Background(), "DELETE FROM admin_jobs WHERE id=$1", job.ID) })
	executor := finishingRefresh{started: make(chan struct{})}
	worker := NewRunner(NewRepository(r.pool), nil, nil, nil, executor, nil, nil, nil, nil)
	done := make(chan struct{})
	go func() { worker.runNext(); close(done) }()
	select {
	case <-executor.started:
	case <-time.After(5 * time.Second):
		t.Fatal("worker did not start")
	}
	// The v1 running-job cancel path: it cancels the context through the
	// registry without marking the row.
	if !worker.cancelRegistry.Cancel(job.ID) {
		t.Fatal("running refresh is not registered for cancellation")
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("worker did not finish")
	}
	terminal, err := r.GetByID(t.Context(), job.ID)
	if err != nil || terminal.Status != StatusCompleted {
		t.Fatalf("outcome %v %+v, want completed", err, terminal)
	}
}

// A cancellation requested while a slice is running stops the slice before the
// next prefix. The job ends canceled with the totals of the prefixes deleted so
// far, whether the request arrives through the database flag or the in-process
// cancel registry.
func TestImageCacheCleanupCanceledMidSliceStopsAndKeepsTotals(t *testing.T) {
	for _, via := range []string{"flag", "registry"} {
		t.Run(via, func(t *testing.T) {
			r := lifecycleRepo(t)
			prefixes := cleanupPrefixes(8)
			job := queueImageCacheCleanupJob(t, r, prefixes)
			var runner *Runner
			store := &cleanupStore{deleteFn: func(ctx context.Context, call int, _ string) (int, error) {
				if call == 3 {
					if _, err := r.RequestCancellation(context.Background(), job.ID); err != nil {
						t.Errorf("request cancellation: %v", err)
					}
					if via == "registry" && !runner.cancelRegistry.Cancel(job.ID) {
						t.Error("cleanup is not registered for cancellation")
					}
					return stallUntilDone(ctx)
				}
				return 1, nil
			}}
			runner = imageCacheCleanupRunner(r, store, time.Minute)
			if via == "flag" {
				runner.heartbeatInterval = 50 * time.Millisecond
			}

			started := time.Now()
			runner.runNext()
			if elapsed := time.Since(started); elapsed > 30*time.Second {
				t.Fatalf("cancellation took %s; the slice ran to its deadline", elapsed)
			}

			canceled, err := r.GetByID(t.Context(), job.ID)
			if err != nil {
				t.Fatal(err)
			}
			if canceled.Status != StatusCancelled || canceled.ProgressCurrent != 3 || canceled.ProgressTotal != 8 {
				t.Fatalf("status=%s progress=%d/%d, want canceled 3/8", canceled.Status, canceled.ProgressCurrent, canceled.ProgressTotal)
			}
			if !strings.Contains(canceled.Message, "canceled") || strings.Contains(canceled.Message, "completed") {
				t.Fatalf("message %q should report the cancellation", canceled.Message)
			}
			if got := imageCacheCleanupResultOf(t, canceled); got.DeletedPrefixes != 3 || got.DeletedS3Objects != 3 {
				t.Fatalf("canceled result %+v, want the 3 prefixes deleted before cancellation", got)
			}
			if calls := store.attempted(); len(calls) != 4 {
				t.Fatalf("attempted %v, want no deletes after cancellation", calls)
			}
		})
	}
}

// A cancellation that lands after the claim but before the slice registers
// with the cancel registry finds no callback to run. The slice checks the flag
// before its first delete, so it deletes nothing rather than running until its
// first cancel poll.
func TestImageCacheCleanupCanceledBeforeRegisterDeletesNothing(t *testing.T) {
	r := lifecycleRepo(t)
	job := queueImageCacheCleanupJob(t, r, cleanupPrefixes(4))
	store := &cleanupStore{deleteFn: func(context.Context, int, string) (int, error) { return 1, nil }}
	runner := imageCacheCleanupRunner(r, store, time.Minute)
	runner.heartbeatInterval = time.Hour

	claimed, err := r.ClaimNextQueued(t.Context(), JobTypeImageCacheCleanup)
	if err != nil || claimed == nil || claimed.ID != job.ID {
		t.Fatalf("claim: %+v %v", claimed, err)
	}
	if _, err := r.RequestCancellation(t.Context(), job.ID); err != nil {
		t.Fatalf("request cancellation: %v", err)
	}
	if runner.cancelRegistry.Cancel(job.ID) {
		t.Fatal("cleanup registered before its slice started")
	}
	runner.repo = runner.repo.withClaim(claimed)
	runner.executeImageCacheCleanup(claimed)

	canceled, err := r.GetByID(t.Context(), job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if canceled.Status != StatusCancelled || canceled.ProgressCurrent != 0 {
		t.Fatalf("status=%s progress=%d/%d, want canceled before the first prefix", canceled.Status, canceled.ProgressCurrent, canceled.ProgressTotal)
	}
	if calls := store.attempted(); len(calls) != 0 {
		t.Fatalf("attempted %v, want no deletes after cancellation", calls)
	}
}
