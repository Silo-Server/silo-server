package scanqueue

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	evt "github.com/Silo-Server/silo-server/internal/events"
	"github.com/Silo-Server/silo-server/internal/libraryingest"
	"github.com/Silo-Server/silo-server/internal/models"
)

// openDirectRunTestRepository connects to the test database, seeds one
// library, and returns a repository over that pool. An optional tracer sees
// every statement the pool sends.
func openDirectRunTestRepository(t *testing.T, tracer ...pgx.QueryTracer) (context.Context, *pgxpool.Pool, *Repository, int) {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}

	ctx := context.Background()
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("parse test database url: %v", err)
	}
	if len(tracer) > 0 {
		cfg.ConnConfig.Tracer = tracer[0]
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("connect test database: %v", err)
	}
	t.Cleanup(pool.Close)

	name := fmt.Sprintf("scanqueue-direct-run-%d", time.Now().UnixNano())
	var folderID int
	if err := pool.QueryRow(ctx, `
		INSERT INTO media_folders (type, name, enabled)
		VALUES ('series', $1, true)
		RETURNING id`,
		name,
	).Scan(&folderID); err != nil {
		t.Fatalf("seed media folder: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = $1`, folderID)
	})

	return ctx, pool, NewRepository(pool), folderID
}

type overlapTestFolders struct{ folder *models.MediaFolder }

func (f overlapTestFolders) GetByID(context.Context, int) (*models.MediaFolder, error) {
	return f.folder, nil
}

// shutdownTestIngester blocks every ingest until its context ends, as a long
// scan does when the process shuts down. With block unset it returns err, or
// completes when err is nil. With cleanup set, a blocked ingest returns only
// once that closes, as a scan does that still has to give back its match jobs.
type shutdownTestIngester struct {
	block   bool
	started chan struct{}
	cleanup chan struct{}
	err     error
}

func (i *shutdownTestIngester) ingest(ctx context.Context) (*libraryingest.Result, error) {
	if !i.block {
		if i.err != nil {
			return nil, i.err
		}
		return &libraryingest.Result{}, nil
	}
	close(i.started)
	<-ctx.Done()
	if i.cleanup != nil {
		<-i.cleanup
	}
	return nil, ctx.Err()
}

func (i *shutdownTestIngester) IngestFolder(ctx context.Context, _ *models.MediaFolder) (*libraryingest.Result, error) {
	return i.ingest(ctx)
}

func (i *shutdownTestIngester) IngestSubtree(ctx context.Context, _ *models.MediaFolder, _ string) (*libraryingest.Result, error) {
	return i.ingest(ctx)
}

func (i *shutdownTestIngester) IngestFile(ctx context.Context, _ *models.MediaFolder, _ string) (*libraryingest.Result, error) {
	return i.ingest(ctx)
}

// startShutdownTestRun starts a library scan run and records a second request
// for the same library on it as an owed follow-up.
func startShutdownTestRun(t *testing.T, ctx context.Context, repo *Repository, folderID int) *models.ScanRun {
	t.Helper()
	run, created, err := repo.Create(ctx, CreateInput{LibraryID: folderID, Mode: ModeLibrary, Trigger: "scheduled"})
	if err != nil || !created {
		t.Fatalf("create library run: created=%v err=%v", created, err)
	}
	run, err = repo.Start(ctx, run.ID)
	if err != nil {
		t.Fatalf("start library run: %v", err)
	}
	coalesced, created, err := repo.Create(ctx, CreateInput{LibraryID: folderID, Mode: ModeLibrary, Trigger: "autoscan:sonarr"})
	if err != nil || created || coalesced.ID != run.ID || coalesced.FollowupTrigger != "autoscan:sonarr" {
		t.Fatalf("coalesce request into running run: created=%v err=%v run=%#v", created, err, coalesced)
	}
	return coalesced
}

func processUntilStarted(t *testing.T, svc *Service, run *models.ScanRun, started <-chan struct{}) <-chan struct{} {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); svc.process(run) }()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("scan never started")
	}
	return done
}

func waitProcessed(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("scan did not stop")
	}
}

// TestShutdownRequeuesRunningScanWithFollowUpDB pins that a scan cut short by
// shutdown goes back to the queue with its owed follow-up, so the next
// process scans it and then serves the request coalesced into it. Before, the
// worker ended the run and both were lost for good.
func TestShutdownRequeuesRunningScanWithFollowUpDB(t *testing.T) {
	ctx, _, repo, folderID := openDirectRunTestRepository(t)
	folder := &models.MediaFolder{ID: folderID, Type: "series", Enabled: true}
	appCtx, shutdown := context.WithCancel(context.Background())
	defer shutdown()
	ingester := &shutdownTestIngester{block: true, started: make(chan struct{})}
	svc := NewService(repo, overlapTestFolders{folder: folder}, ingester, nil, appCtx, 1, 1)

	run := startShutdownTestRun(t, ctx, repo, folderID)
	done := processUntilStarted(t, svc, run, ingester.started)
	if _, err := repo.UpdateProgress(ctx, run.ID, run.StartedAt, &evt.ScanRunResult{Message: "Processing files", FilesProcessed: 5, TotalFiles: 10}); err != nil {
		t.Fatalf("record progress: %v", err)
	}
	shutdown()
	waitProcessed(t, done)

	got, err := repo.GetByID(ctx, run.ID)
	if err != nil {
		t.Fatalf("load run: %v", err)
	}
	if got.Status != StatusAccepted || got.StartedAt != nil || got.HeartbeatAt != nil || got.CompletedAt != nil {
		t.Fatalf("run after shutdown = status %s started %v heartbeat %v completed %v, want accepted and unclaimed",
			got.Status, got.StartedAt, got.HeartbeatAt, got.CompletedAt)
	}
	if string(got.ResultPayload) != "{}" {
		t.Fatalf("progress after shutdown = %s, want the interrupted attempt's progress cleared", got.ResultPayload)
	}
	if got.FollowupTrigger != "autoscan:sonarr" {
		t.Fatalf("follow-up trigger after shutdown = %q, want autoscan:sonarr", got.FollowupTrigger)
	}

	// The next process claims the same run, finishes it, and enqueues the
	// follow-up it still owes.
	restarted := NewService(repo, overlapTestFolders{folder: folder}, &shutdownTestIngester{}, nil, context.Background(), 1, 1)
	claimed, err := repo.Start(ctx, run.ID)
	if err != nil {
		t.Fatalf("claim requeued run: %v", err)
	}
	restarted.process(claimed)
	if got, err := repo.GetByID(ctx, run.ID); err != nil || got.Status != StatusCompleted {
		t.Fatalf("requeued run after restart = %#v, %v; want completed", got, err)
	}
	followUp := activeLibraryRun(t, repo, folderID)
	if followUp == nil || followUp.ID == run.ID || followUp.Status != StatusAccepted || followUp.Trigger != "autoscan:sonarr" {
		t.Fatalf("follow-up run = %#v, want a new accepted autoscan:sonarr run", followUp)
	}
}

// TestStoppedServiceIsDoneOnceItsScanHasEndedDB pins that Done closes only
// after a scan cut short by shutdown has cleaned up and its run is back in the
// queue. The server closes the database after that, and what a scan could not
// give back by then stays claimed for hours.
func TestStoppedServiceIsDoneOnceItsScanHasEndedDB(t *testing.T) {
	ctx, _, repo, folderID := openDirectRunTestRepository(t)
	appCtx, shutdown := context.WithCancel(context.Background())
	defer shutdown()
	ingester := &shutdownTestIngester{block: true, started: make(chan struct{}), cleanup: make(chan struct{})}
	cleanUp := sync.OnceFunc(func() { close(ingester.cleanup) })
	defer cleanUp()
	folder := &models.MediaFolder{ID: folderID, Type: "series", Enabled: true}
	svc := NewService(repo, overlapTestFolders{folder: folder}, ingester, nil, appCtx, 1, 1)
	run, _, err := repo.Create(ctx, CreateInput{LibraryID: folderID, Mode: ModeLibrary, Trigger: "scheduled"})
	if err != nil {
		t.Fatalf("create library run: %v", err)
	}
	svc.Start(nil)
	waitProcessed(t, ingester.started)
	if got, err := repo.GetByID(ctx, run.ID); err != nil || got.Status != StatusRunning {
		t.Fatalf("run the service started = %#v, %v; want this one", got, err)
	}

	shutdown()
	select {
	case <-svc.Done():
		t.Fatal("the service was done while its scan still cleaned up")
	case <-time.After(50 * time.Millisecond):
	}
	cleanUp()
	waitProcessed(t, svc.Done())
	if got, err := repo.GetByID(ctx, run.ID); err != nil || got.Status != StatusAccepted {
		t.Fatalf("run once the service was done = %#v, %v; want it back in the queue", got, err)
	}
}

// claimAgain requeues run as the stale-run requeue would and claims it again,
// as a worker on another replica would, and returns the new claim.
func claimAgain(t *testing.T, ctx context.Context, repo *Repository, run *models.ScanRun) *models.ScanRun {
	t.Helper()
	if _, changed, err := repo.Requeue(ctx, run.ID, run.StartedAt); err != nil || !changed {
		t.Fatalf("requeue run: changed=%v err=%v", changed, err)
	}
	again, err := repo.Start(ctx, run.ID)
	if err != nil {
		t.Fatalf("claim run again: %v", err)
	}
	if again.StartedAt == nil || again.StartedAt.Equal(*run.StartedAt) {
		t.Fatalf("second claim started at %v, want a start time other than the first claim's %v", again.StartedAt, run.StartedAt)
	}
	return again
}

// TestRunningScanStopsWhenItsClaimEndsElsewhereDB pins that a worker stops its
// scan at the next heartbeat once its run is canceled on another replica, or
// requeued as stale and claimed again, and leaves the run to that cancel or
// claim. Before, only the replica that took the cancel stopped its own scans,
// and a worker kept heartbeating a later claim, so the scan ran to the end.
func TestRunningScanStopsWhenItsClaimEndsElsewhereDB(t *testing.T) {
	for _, tc := range []struct {
		name string
		// end ends the worker's claim from outside it and returns the status
		// and claim the run must keep.
		end func(t *testing.T, ctx context.Context, repo *Repository, run *models.ScanRun) (string, *time.Time)
	}{
		{
			name: "canceled on another replica",
			end: func(t *testing.T, ctx context.Context, repo *Repository, run *models.ScanRun) (string, *time.Time) {
				other := NewService(repo, nil, nil, nil, context.Background(), 1, 1)
				if _, err := other.CancelByLibrary(ctx, run.MediaFolderID); err != nil {
					t.Fatalf("cancel library scans on another replica: %v", err)
				}
				return StatusCancelled, run.StartedAt
			},
		},
		{
			name: "requeued and claimed again",
			end: func(t *testing.T, ctx context.Context, repo *Repository, run *models.ScanRun) (string, *time.Time) {
				return StatusRunning, claimAgain(t, ctx, repo, run).StartedAt
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, _, repo, folderID := openDirectRunTestRepository(t)
			folder := &models.MediaFolder{ID: folderID, Type: "series", Enabled: true}
			appCtx, stop := context.WithCancel(context.Background())
			t.Cleanup(stop)
			ingester := &shutdownTestIngester{block: true, started: make(chan struct{})}
			svc := NewService(repo, overlapTestFolders{folder: folder}, ingester, nil, appCtx, 1, 1)
			svc.heartbeatInterval = 20 * time.Millisecond

			run := startShutdownTestRun(t, ctx, repo, folderID)
			done := processUntilStarted(t, svc, run, ingester.started)
			wantStatus, wantClaim := tc.end(t, ctx, repo, run)
			waitProcessed(t, done)

			got, err := repo.GetByID(ctx, run.ID)
			if err != nil {
				t.Fatalf("load run: %v", err)
			}
			if got.Status != wantStatus || got.StartedAt == nil || !got.StartedAt.Equal(*wantClaim) || got.FollowupTrigger != "autoscan:sonarr" {
				t.Fatalf("run after the worker stopped = status %s started %v follow-up %q, want %s started %v with its follow-up",
					got.Status, got.StartedAt, got.FollowupTrigger, wantStatus, wantClaim)
			}
		})
	}
}

// TestStaleWorkerLeavesALaterClaimRunningDB pins that a worker whose run was
// requeued as stale and claimed again cannot end the later claim, whichever
// way its own scan ends, even before its heartbeat notices. Before, the stale
// worker completed, failed or canceled the run under the later claim.
func TestStaleWorkerLeavesALaterClaimRunningDB(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{name: "scan completes"},
		{name: "scan fails", err: errors.New("read library: input/output error")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, _, repo, folderID := openDirectRunTestRepository(t)
			folder := &models.MediaFolder{ID: folderID, Type: "series", Enabled: true}
			svc := NewService(repo, overlapTestFolders{folder: folder}, &shutdownTestIngester{err: tc.err}, nil, context.Background(), 1, 1)

			stale := startShutdownTestRun(t, ctx, repo, folderID)
			later := claimAgain(t, ctx, repo, stale)
			svc.process(stale)

			got, err := repo.GetByID(ctx, stale.ID)
			if err != nil {
				t.Fatalf("load run: %v", err)
			}
			if got.Status != StatusRunning || got.StartedAt == nil || !got.StartedAt.Equal(*later.StartedAt) || got.FollowupTrigger != "autoscan:sonarr" {
				t.Fatalf("run after the stale worker finished = status %s started %v follow-up %q, want the later claim (started %v) left running with its follow-up",
					got.Status, got.StartedAt, got.FollowupTrigger, later.StartedAt)
			}
		})
	}
}

// TestStaleRequeueClearsTheAbandonedProgressDB pins that a run requeued as
// stale goes back to the queue with no progress, as a shutdown requeue does
// (issue #2983). Before, the queued run and its next attempt showed the dead
// attempt's phase and file counts.
func TestStaleRequeueClearsTheAbandonedProgressDB(t *testing.T) {
	ctx, pool, repo, folderID := openDirectRunTestRepository(t)
	run := startShutdownTestRun(t, ctx, repo, folderID)
	if _, err := repo.UpdateProgress(ctx, run.ID, run.StartedAt, &evt.ScanRunResult{Message: "Processing files", FilesProcessed: 5, TotalFiles: 10}); err != nil {
		t.Fatalf("record progress: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE scan_runs SET heartbeat_at = NOW() - INTERVAL '1 hour' WHERE id = $1`, run.ID); err != nil {
		t.Fatalf("age heartbeat: %v", err)
	}
	if _, err := repo.RequeueStaleRunning(ctx, time.Minute); err != nil {
		t.Fatalf("requeue stale runs: %v", err)
	}

	got, err := repo.GetByID(ctx, run.ID)
	if err != nil {
		t.Fatalf("load run: %v", err)
	}
	if got.Status != StatusAccepted || got.StartedAt != nil || string(got.ResultPayload) != "{}" {
		t.Fatalf("run after stale requeue = status %s started %v progress %s, want accepted and unclaimed with no progress",
			got.Status, got.StartedAt, got.ResultPayload)
	}
	if got.FollowupTrigger != "autoscan:sonarr" {
		t.Fatalf("follow-up trigger after stale requeue = %q, want autoscan:sonarr", got.FollowupTrigger)
	}
}

func TestScanResultStoragePreservesZeroOutcomeDB(t *testing.T) {
	ctx, _, repo, folderID := openDirectRunTestRepository(t)
	run := startShutdownTestRun(t, ctx, repo, folderID)
	progress := evt.ScanRunResult{
		New: 1, Updated: 2, Unchanged: 3, Missing: 4, MissingSkippedProtected: 5,
		FilesDeleted: 6, MembershipsRemoved: 7, ItemsDeleted: 8, MatchedFiles: 9,
		RetriedItems: 10, StillUnmatchedWarnings: 11, Errors: 12,
		Phase: "scanning", Message: "Processing files", CurrentScope: "season",
		TotalFiles: 30, FilesDiscovered: 23, FilesProcessed: 15,
	}
	running, err := repo.UpdateProgress(ctx, run.ID, run.StartedAt, &progress)
	if err != nil {
		t.Fatal(err)
	}
	if got := toEventRun(running).Result; got == nil || *got != progress {
		t.Fatalf("progress from storage = %+v, want %+v", got, progress)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(running.ResultPayload, &fields); err != nil {
		t.Fatal(err)
	}
	if _, ok := fields["skipped"]; ok {
		t.Errorf("stored zero counter in progress: %s", running.ResultPayload)
	}

	// An empty object means no result. A finished scan that found nothing
	// must still publish a result with zero counters.
	done, err := repo.Complete(ctx, run.ID, run.StartedAt, &evt.ScanRunResult{})
	if err != nil {
		t.Fatal(err)
	}
	got := toEventRun(done).Result
	if got == nil || *got != (evt.ScanRunResult{}) {
		t.Fatalf("zero outcome from storage = %+v", got)
	}
	var counters map[string]int
	if err := json.Unmarshal(done.ResultPayload, &counters); err != nil {
		t.Fatal(err)
	}
	if n, ok := counters["new"]; !ok || n != 0 || len(counters) != 1 {
		t.Errorf("stored zero outcome = %s, want only new=0", done.ResultPayload)
	}
	wire, _ := json.Marshal(got)
	var published map[string]int
	if err := json.Unmarshal(wire, &published); err != nil {
		t.Fatal(err)
	}
	if n, ok := published["skipped"]; !ok || n != 0 {
		t.Errorf("published result lost skipped=0: %s", wire)
	}
}

// scanRunStatementTracer records every statement Postgres answered with an
// error (Postgres logs each one as ERROR whether or not the caller handles
// it). When afterEmptyInsert is set, it runs once right after an INSERT that
// stored no row, before the caller can look up the run that owns the scope.
// afterEmptyUpdate runs once after an UPDATE that found no row.
type scanRunStatementTracer struct {
	mu               sync.Mutex
	rejected         []error
	afterEmptyInsert func()
	afterEmptyUpdate func()
}

func (t *scanRunStatementTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	return ctx
}

func (t *scanRunStatementTracer) TraceQueryEnd(_ context.Context, _ *pgx.Conn, data pgx.TraceQueryEndData) {
	t.mu.Lock()
	if data.Err != nil {
		t.rejected = append(t.rejected, data.Err)
	}
	var hook func()
	if data.Err == nil && data.CommandTag.String() == "INSERT 0 0" {
		hook, t.afterEmptyInsert = t.afterEmptyInsert, nil
	}
	if data.Err == nil && data.CommandTag.String() == "UPDATE 0" {
		hook, t.afterEmptyUpdate = t.afterEmptyUpdate, nil
	}
	t.mu.Unlock()
	if hook != nil {
		hook()
	}
}

func (t *scanRunStatementTracer) arm(hook func()) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.afterEmptyInsert = hook
}

func (t *scanRunStatementTracer) armEmptyUpdate(hook func()) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.afterEmptyUpdate = hook
}

func (t *scanRunStatementTracer) rejectedStatements() []error {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]error(nil), t.rejected...)
}

// TestCreateOnClaimedScopeJoinsTheActiveRunDB pins how a scan request for a
// scope that already has a queued or running run is handled (issue #3441).
// It joins that run without tripping idx_scan_runs_active_scope; before,
// every such request left a duplicate key ERROR in the Postgres log. And when
// the run it collided with finishes before the request can join it, the
// request queues a new run instead of failing.
func TestCreateOnClaimedScopeJoinsTheActiveRunDB(t *testing.T) {
	tracer := &scanRunStatementTracer{}
	ctx, _, repo, folderID := openDirectRunTestRepository(t, tracer)
	input := CreateInput{LibraryID: folderID, Mode: ModeLibrary, Trigger: "task:scan_libraries"}

	run, created, err := repo.Create(ctx, input)
	if err != nil || !created {
		t.Fatalf("create library run: created=%v err=%v", created, err)
	}
	queued, created, err := repo.Create(ctx, input)
	if err != nil || created || queued.ID != run.ID {
		t.Fatalf("request on queued run: created=%v err=%v run=%#v", created, err, queued)
	}
	run, err = repo.Start(ctx, run.ID)
	if err != nil {
		t.Fatalf("start library run: %v", err)
	}
	running, created, err := repo.Create(ctx, input)
	if err != nil || created || running.ID != run.ID || running.FollowupTrigger != input.Trigger {
		t.Fatalf("request on running run: created=%v err=%v run=%#v", created, err, running)
	}
	batch, batchCreated, err := repo.CreateBatch(ctx, []CreateInput{input, input})
	if err != nil || len(batch) != 2 || batchCreated[0] || batchCreated[1] || batch[0].ID != run.ID || batch[1].ID != run.ID {
		t.Fatalf("batch request on running run: created=%v err=%v runs=%#v", batchCreated, err, batch)
	}
	if rejected := tracer.rejectedStatements(); len(rejected) != 0 {
		t.Fatalf("Postgres rejected %d statement(s): %v", len(rejected), rejected)
	}

	// A separate scope whose run has no owed follow-up, so finishing it frees
	// the scope.
	subtree := CreateInput{LibraryID: folderID, Mode: ModeSubtree, Path: "Show", Trigger: "autoscan:sonarr"}
	claim, created, err := repo.Create(ctx, subtree)
	if err != nil || !created {
		t.Fatalf("create subtree run: created=%v err=%v", created, err)
	}
	claim, err = repo.Start(ctx, claim.ID)
	if err != nil {
		t.Fatalf("start subtree run: %v", err)
	}
	tracer.arm(func() {
		if _, err := repo.Complete(context.Background(), claim.ID, claim.StartedAt, nil); err != nil {
			t.Errorf("complete the run mid-request: %v", err)
		}
	})
	next, created, err := repo.Create(ctx, subtree)
	if err != nil || !created || next.ID == claim.ID {
		t.Fatalf("request after the active run finished: created=%v err=%v run=%#v", created, err, next)
	}
}

// Another request can claim the scope again after its run ends, and that run
// can end before this request joins it too. The request must still be queued.
func TestCreateOutlastsRepeatedlyEndingRunsDB(t *testing.T) {
	tracer := &scanRunStatementTracer{}
	ctx, _, repo, folderID := openDirectRunTestRepository(t, tracer)
	input := CreateInput{LibraryID: folderID, Mode: ModeLibrary, Trigger: "scheduled"}
	claim := func() string {
		run, created, err := repo.Create(ctx, input)
		if err != nil || !created {
			t.Errorf("claim the scope: created=%v err=%v", created, err)
			return ""
		}
		return run.ID
	}
	end := func(id string) {
		if _, ended, err := repo.MarkCancelled(ctx, id); err != nil || !ended {
			t.Errorf("end run %q: ended=%v err=%v", id, ended, err)
		}
	}

	first := claim()
	var second string
	tracer.arm(func() {
		end(first)
		tracer.armEmptyUpdate(func() {
			second = claim()
			tracer.arm(func() { end(second) })
		})
	})
	run, created, err := repo.Create(ctx, input)
	if second == "" {
		t.Fatal("the scope was not claimed a second time")
	}
	if err != nil || !created || run.Status != StatusAccepted || run.ID == first || run.ID == second {
		t.Fatalf("request after two runs ended: created=%v err=%v run=%#v", created, err, run)
	}
}

func TestCoalesceReadsOnlyActiveScopeDB(t *testing.T) {
	ctx, pool, repo, _ := openDirectRunTestRepository(t)
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// A generic plan must be able to use the partial unique index even
	// when every historical run belongs to the same scope.
	if _, err := tx.Exec(ctx, `
		SET LOCAL plan_cache_mode = force_generic_plan;
		CREATE TEMP TABLE scan_runs (LIKE public.scan_runs INCLUDING ALL) ON COMMIT DROP;
		INSERT INTO scan_runs (id, media_folder_id, mode, status, requested_at)
		SELECT n::text, 1, 'library', 'completed', NOW() - n * INTERVAL '1 second'
		FROM generate_series(1, 1000) n;
		INSERT INTO scan_runs (id, media_folder_id, mode, status)
		VALUES ('active', 1, 'library', 'running');
		ANALYZE scan_runs`); err != nil {
		t.Fatal(err)
	}
	run, err := repo.coalesceIntoActive(ctx, tx, CreateInput{LibraryID: 1, Mode: ModeLibrary, Trigger: "scheduled"})
	if err != nil || run.ID != "active" || run.FollowupTrigger != "scheduled" {
		t.Fatalf("coalescing into active scan: %+v, %v", run, err)
	}
	var reads int
	if err := tx.QueryRow(ctx, `SELECT seq_tup_read + idx_tup_fetch FROM pg_stat_xact_user_tables
		WHERE relid = 'scan_runs'::regclass`).Scan(&reads); err != nil {
		t.Fatal(err)
	}
	if reads < 1 || reads > 2 {
		t.Fatalf("coalescing one request read %d scan runs, want only the active run", reads)
	}
}

func activeLibraryRun(t *testing.T, repo *Repository, folderID int) *models.ScanRun {
	t.Helper()
	runs, err := repo.ListActive(t.Context())
	if err != nil {
		t.Fatalf("list active runs: %v", err)
	}
	for _, run := range runs {
		if run.MediaFolderID == folderID && run.Mode == ModeLibrary {
			return run
		}
	}
	return nil
}
