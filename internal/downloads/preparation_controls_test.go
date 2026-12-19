package downloads

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

func TestPreparationControlsPauseResumeAndCancel(t *testing.T) {
	repo, pool, fileID := newArtifactTestRepo(t)
	ctx := context.Background()
	var mu sync.Mutex
	var changed []string
	var published []*Download
	m := &ArtifactManager{
		repo:      repo,
		downloads: NewRepository(pool),
		owner:     "api-test",
		notify: func(_ context.Context, d *Download) {
			mu.Lock()
			published = append(published, d)
			mu.Unlock()
		},
		prepNotify: func(_ context.Context, e PreparationEvent) {
			mu.Lock()
			changed = append(changed, e.ArtifactID)
			mu.Unlock()
		},
	}
	ensure := func(hash string) string {
		t.Helper()
		row, _, err := repo.EnsureQueued(ctx, newArtifact(t, fileID, hash))
		if err != nil {
			t.Fatal(err)
		}
		return row.ID
	}
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	queued := ensure("hash-ctl-queued")
	running := ensure("hash-ctl-running")
	retrying := ensure("hash-ctl-retrying")
	failed := ensure("hash-ctl-failed")
	ready := ensure("hash-ctl-ready")
	exec(`UPDATE download_artifacts
		SET status = 'running', attempts = 2, lease_owner = 'worker-elsewhere', lease_expires_at = now() + interval '1 minute',
		    started_at = now(), worker_kind = 'node', worker_node_id = 3, worker_name = 'gpu-01',
		    progress_encoded_seconds = 30, progress_duration_seconds = 120, progress_speed = 2, progress_updated_at = now()
		WHERE id = $1`, running)
	exec(`UPDATE download_artifacts SET attempts = 1, next_retry_at = now() + interval '10 minutes' WHERE id = $1`, retrying)
	exec(`UPDATE download_artifacts SET status = 'failed', attempts = 3, completed_at = now() WHERE id = $1`, failed)
	exec(`UPDATE download_artifacts SET status = 'ready', completed_at = now() WHERE id = $1`, ready)
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, `DELETE FROM download_artifacts WHERE id = ANY($1)`, []string{queued, running, retrying, failed, ready})
	})
	seedPreparationRequester(t, pool, fileID, running, StatusPreparing)
	linkRecoveryDownload(t, pool, fileID, queued, StatusPreparing)
	linkRecoveryDownload(t, pool, fileID, ready, StatusReady)

	outcomes := func(results []PreparationResult) map[string]PreparationOutcome {
		out := make(map[string]PreparationOutcome, len(results))
		for _, r := range results {
			out[r.ArtifactID] = r.Outcome
		}
		return out
	}

	// Pause: unfinished jobs pause, a failed one cannot, a finished or
	// unknown one is not found. Repeated ids report once, in request order.
	results, err := m.PausePreparations(ctx, []string{queued, running, retrying, failed, ready, "missing-job", queued})
	if err != nil {
		t.Fatalf("PausePreparations: %v", err)
	}
	wantOrder := []string{queued, running, retrying, failed, ready, "missing-job"}
	var gotOrder []string
	for _, r := range results {
		gotOrder = append(gotOrder, r.ArtifactID)
	}
	if !reflect.DeepEqual(gotOrder, wantOrder) {
		t.Fatalf("result order = %v, want %v", gotOrder, wantOrder)
	}
	want := map[string]PreparationOutcome{
		queued: PreparationApplied, running: PreparationApplied, retrying: PreparationApplied,
		failed: PreparationNotApplicable, ready: PreparationNotFound, "missing-job": PreparationNotFound,
	}
	if got := outcomes(results); !reflect.DeepEqual(got, want) {
		t.Fatalf("pause outcomes = %v, want %v", got, want)
	}
	if len(changed) != 3 {
		t.Fatalf("pause announced %v, want the three paused jobs", changed)
	}

	// The running attempt lost its lease and live state, its attempt was
	// refunded, and it cannot be claimed during the stop grace.
	var status string
	var attempts int
	var leaseOwner *string
	var workerKind string
	var startedAt, progressAt *time.Time
	var graceLeft float64
	if err := pool.QueryRow(ctx, `SELECT status, attempts, lease_owner, worker_kind, started_at, progress_updated_at,
		EXTRACT(EPOCH FROM lease_expires_at - now()) FROM download_artifacts WHERE id = $1`, running).
		Scan(&status, &attempts, &leaseOwner, &workerKind, &startedAt, &progressAt, &graceLeft); err != nil {
		t.Fatal(err)
	}
	if status != ArtifactQueued || attempts != 1 || leaseOwner != nil || workerKind != "" || startedAt != nil || progressAt != nil {
		t.Fatalf("paused running job = status %q attempts %d lease %v worker %q started %v progress %v", status, attempts, leaseOwner, workerKind, startedAt, progressAt)
	}
	if graceLeft < pauseClaimGrace.Seconds()-5 {
		t.Fatalf("paused running job claimable in %.0fs, want about %v", graceLeft, pauseClaimGrace)
	}
	// The worker that lost the job is fenced out of every write.
	if ok, err := repo.Heartbeat(ctx, running, "worker-elsewhere", time.Minute); err != nil || ok {
		t.Fatalf("stale Heartbeat = (%v, %v), want fenced", ok, err)
	}
	if applied, err := repo.MarkReady(ctx, running, "worker-elsewhere", "/tmp/x", 0, "", "", "", 10, nil); err != nil || applied {
		t.Fatalf("stale MarkReady = (%v, %v), want fenced", applied, err)
	}

	results, err = m.PausePreparations(ctx, []string{queued})
	if err != nil || len(results) != 1 || results[0].Outcome != PreparationUnchanged {
		t.Fatalf("second pause = (%+v, %v), want unchanged", results, err)
	}

	list, err := NewPreparationReader(pool, nil).List(ctx, 500)
	if err != nil {
		t.Fatal(err)
	}
	if list.Counts.Paused < 3 {
		t.Fatalf("paused count = %d, want at least 3", list.Counts.Paused)
	}
	for _, item := range list.Items {
		switch item.ArtifactID {
		case queued, running, retrying:
			if item.State != PreparationPaused || item.PausedAt == nil || item.QueuePosition != 0 || item.NextRetryAt != nil {
				t.Fatalf("paused item = %+v", item)
			}
		}
	}

	// No worker claims a paused job, even once its backoff and stop grace
	// have elapsed.
	exec(`UPDATE download_artifacts SET next_retry_at = now() - interval '1 second' WHERE id = $1`, retrying)
	exec(`UPDATE download_artifacts SET lease_expires_at = now() - interval '1 second' WHERE id = $1`, running)
	for {
		claim, err := repo.ClaimNext(ctx, "worker-drain", time.Minute, nil)
		if errors.Is(err, ErrNoArtifactJob) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if claim.ID == queued || claim.ID == running || claim.ID == retrying {
			t.Fatalf("claimed paused job %s", claim.ID)
		}
		_, _ = pool.Exec(ctx, `UPDATE download_artifacts SET status = 'failed', lease_owner = NULL, completed_at = now() WHERE id = $1`, claim.ID)
	}
	exec(`UPDATE download_artifacts SET next_retry_at = now() + interval '10 minutes' WHERE id = $1`, retrying)
	exec(`UPDATE download_artifacts SET lease_expires_at = now() + interval '1 minute' WHERE id = $1`, running)

	// Resume returns each job to the state it was paused in.
	results, err = m.ResumePreparations(ctx, []string{queued, retrying, running, failed, ready})
	if err != nil {
		t.Fatalf("ResumePreparations: %v", err)
	}
	want = map[string]PreparationOutcome{
		queued: PreparationApplied, retrying: PreparationApplied, running: PreparationApplied,
		failed: PreparationNotApplicable, ready: PreparationNotFound,
	}
	if got := outcomes(results); !reflect.DeepEqual(got, want) {
		t.Fatalf("resume outcomes = %v, want %v", got, want)
	}
	results, err = m.ResumePreparations(ctx, []string{queued})
	if err != nil || len(results) != 1 || results[0].Outcome != PreparationUnchanged {
		t.Fatalf("second resume = (%+v, %v), want unchanged", results, err)
	}
	list, err = NewPreparationReader(pool, nil).List(ctx, 500)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range list.Items {
		switch item.ArtifactID {
		case queued:
			if item.State != PreparationQueued || item.QueuePosition < 1 {
				t.Fatalf("resumed queued item = %+v", item)
			}
		case retrying:
			if item.State != PreparationRetrying {
				t.Fatalf("resumed retrying item = %+v", item)
			}
		case running:
			// Resumed inside its stop grace: listed as queued, not as a retry.
			if item.State != PreparationQueued || item.NextRetryAt != nil {
				t.Fatalf("resumed running item = %+v", item)
			}
		}
	}
	// The stop grace still keeps workers off the resumed job.
	exec(`UPDATE download_artifacts SET status = 'failed', completed_at = now() WHERE id = $1`, queued)
	for {
		claim, err := repo.ClaimNext(ctx, "worker-drain", time.Minute, nil)
		if errors.Is(err, ErrNoArtifactJob) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if claim.ID == running {
			t.Fatal("claimed a job inside its stop grace")
		}
		_, _ = pool.Exec(ctx, `UPDATE download_artifacts SET status = 'failed', lease_owner = NULL, completed_at = now() WHERE id = $1`, claim.ID)
	}

	// Cancel deletes unfinished and failed jobs and fails their waiting
	// downloads; a finished job and its downloads are left alone.
	changed, published = nil, nil
	results, err = m.CancelPreparations(ctx, []string{queued, running, failed, ready, "missing-job"})
	if err != nil {
		t.Fatalf("CancelPreparations: %v", err)
	}
	want = map[string]PreparationOutcome{
		queued: PreparationApplied, running: PreparationApplied, failed: PreparationApplied,
		ready: PreparationNotFound, "missing-job": PreparationNotFound,
	}
	if got := outcomes(results); !reflect.DeepEqual(got, want) {
		t.Fatalf("cancel outcomes = %v, want %v", got, want)
	}
	var remaining int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM download_artifacts WHERE id = ANY($1)`, []string{queued, running, failed}).Scan(&remaining); err != nil || remaining != 0 {
		t.Fatalf("canceled jobs remaining = (%d, %v)", remaining, err)
	}
	if len(published) != 2 {
		t.Fatalf("published %d download changes, want the two waiting downloads", len(published))
	}
	for _, d := range published {
		if d.Status != StatusFailed || d.ErrorMessage != PreparationCanceledMessage {
			t.Fatalf("canceled download = %+v", d)
		}
	}
	var readyStatus string
	if err := pool.QueryRow(ctx, `SELECT status FROM downloads WHERE artifact_id = $1`, ready).Scan(&readyStatus); err != nil || readyStatus != StatusReady {
		t.Fatalf("ready job's download = (%q, %v)", readyStatus, err)
	}
	if len(changed) != 3 {
		t.Fatalf("cancel announced %v, want the three canceled jobs", changed)
	}
	if _, err := repo.GetByID(ctx, ready); err != nil {
		t.Fatalf("ready job after cancel: %v", err)
	}
}

func TestDownloadLinkedToCanceledPreparationFails(t *testing.T) {
	repo, pool, fileID := newArtifactTestRepo(t)
	ctx := context.Background()
	m := &ArtifactManager{repo: repo, downloads: NewRepository(pool), owner: "api-test"}
	row, _, err := repo.EnsureQueued(ctx, newArtifact(t, fileID, "hash-ctl-canceled-link"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.CancelPreparations(ctx, []string{row.ID}); err != nil {
		t.Fatal(err)
	}

	// A create that read the job before the cancel committed links its new
	// download to the deleted id.
	create := func(id string) *Download {
		t.Helper()
		d := &Download{
			ID: id, UserID: 0, MediaFileID: fileID, ContentID: fileContentID(t, pool, fileID), Kind: KindQueued,
			Status: StatusPreparing, Format: FormatTranscode, ArtifactID: row.ID,
			CreatedAt: time.Now(), UpdatedAt: time.Now(),
		}
		var userID int
		if err := pool.QueryRow(ctx, `INSERT INTO users (username, role, download_allowed) VALUES ($1, 'user', true) RETURNING id`, id).Scan(&userID); err != nil {
			t.Fatal(err)
		}
		d.UserID = userID
		if err := m.downloads.Create(ctx, d); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_, _ = pool.Exec(ctx, `DELETE FROM downloads WHERE id = $1`, id)
			_, _ = pool.Exec(ctx, `DELETE FROM users WHERE id = $1`, userID)
		})
		return d
	}
	suffix := time.Now().UnixNano()

	confirmed, _, err := m.downloads.ConfirmArtifactLink(ctx, create(fmt.Sprintf("ctl-confirm-%d", suffix)))
	if err != nil {
		t.Fatal(err)
	}
	if confirmed.Status != StatusFailed || confirmed.ErrorMessage != PreparationCanceledMessage {
		t.Fatalf("confirmed download = %q %q, want failed with the cancel message", confirmed.Status, confirmed.ErrorMessage)
	}

	// Reconciliation catches one that was never confirmed.
	stranded := create(fmt.Sprintf("ctl-stranded-%d", suffix))
	_, failed, err := m.downloads.ReconcileLinkedDownloads(ctx)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, d := range failed {
		if d.ID == stranded.ID {
			found = d.Status == StatusFailed && d.ErrorMessage == PreparationCanceledMessage
		}
	}
	if !found {
		t.Fatalf("reconcile did not fail the stranded download: %+v", failed)
	}
}

func TestStopLocalAttemptsCancelsOnlyRunningAttemptsOnThisReplica(t *testing.T) {
	m := &ArtifactManager{}
	runningCtx, cancelRunning := context.WithCancel(context.Background())
	defer cancelRunning()
	queuedCtx, cancelQueued := context.WithCancel(context.Background())
	defer cancelQueued()
	untrack := m.trackLocalAttempt("job-running", cancelRunning)
	m.trackLocalAttempt("job-queued", cancelQueued)

	m.stopLocalAttempts([]stoppedArtifact{
		{ID: "job-running", Running: true},
		{ID: "job-queued", Running: false},
		{ID: "job-elsewhere", Running: true},
	})
	if runningCtx.Err() == nil {
		t.Fatal("the running attempt on this replica was not stopped")
	}
	if queuedCtx.Err() != nil {
		t.Fatal("an attempt reported as not running was stopped")
	}

	untrack()
	m.mu.Lock()
	_, tracked := m.localAttempts["job-running"]
	m.mu.Unlock()
	if tracked {
		t.Fatal("a finished attempt is still tracked")
	}
}

// seedPreparationRequester links a managed device download to artifactID.
func seedPreparationRequester(t *testing.T, pool *pgxpool.Pool, fileID int, artifactID, status string) (int, string) {
	t.Helper()
	ctx := context.Background()
	suffix := time.Now().UnixNano()
	var userID int
	if err := pool.QueryRow(ctx,
		`INSERT INTO users (username, role, download_allowed) VALUES ($1, 'user', true) RETURNING id`,
		fmt.Sprintf("prep-user-%d", suffix),
	).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	deviceID := fmt.Sprintf("prep-device-%d", suffix)
	downloadID := fmt.Sprintf("prep-download-%d", suffix)
	repo := NewRepository(pool)
	if err := repo.EnsureDevice(ctx, userID, "profile-prep", deviceID, "Test iPhone", "ios"); err != nil {
		t.Fatal(err)
	}
	if err := repo.Create(ctx, &Download{
		ID: downloadID, UserID: userID, ProfileID: "profile-prep", DeviceID: deviceID, MediaFileID: fileID,
		ContentID: fileContentID(t, pool, fileID), Kind: KindQueued, Status: status,
		Format: FormatTranscode, ArtifactID: artifactID,
		CreatedAt: time.Now(), UpdatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, `DELETE FROM downloads WHERE id = $1`, downloadID)
		_, _ = pool.Exec(ctx, `DELETE FROM user_devices WHERE user_id = $1`, userID)
		_, _ = pool.Exec(ctx, `DELETE FROM users WHERE id = $1`, userID)
	})
	return userID, deviceID
}

// linkRecoveryDownload links one managed download in status to artifactID.
func linkRecoveryDownload(t *testing.T, pool *pgxpool.Pool, fileID int, artifactID, status string) {
	t.Helper()
	ctx := context.Background()
	var userID int
	if err := pool.QueryRow(ctx,
		`INSERT INTO users (username, role, download_allowed) VALUES ($1, 'user', true) RETURNING id`,
		fmt.Sprintf("recovery-user-%d", time.Now().UnixNano()),
	).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	downloadID := fmt.Sprintf("recovery-download-%d", time.Now().UnixNano())
	if err := NewRepository(pool).Create(ctx, &Download{
		ID: downloadID, UserID: userID, MediaFileID: fileID,
		ContentID: fileContentID(t, pool, fileID), Kind: KindQueued, Status: status,
		Format: FormatTranscode, ArtifactID: artifactID, FileSize: 4242,
		CreatedAt: time.Now(), UpdatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, `DELETE FROM downloads WHERE id = $1`, downloadID)
		_, _ = pool.Exec(ctx, `DELETE FROM users WHERE id = $1`, userID)
	})
}

// requesterDownloadID returns the id of the download seedPreparationRequester
// linked for userID.
func requesterDownloadID(t *testing.T, pool *pgxpool.Pool, userID int) string {
	t.Helper()
	var id string
	if err := pool.QueryRow(context.Background(), `SELECT id FROM downloads WHERE user_id = $1`, userID).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestDeletingTheLastDownloadStopsItsPreparationDB(t *testing.T) {
	repo, pool, fileID := newArtifactTestRepo(t)
	ctx := context.Background()
	m := &ArtifactManager{repo: repo, downloads: NewRepository(pool), owner: "api-test"}
	svc := &Service{repo: m.downloads, artifacts: m}
	ensure := func(hash string) string {
		t.Helper()
		row, _, err := repo.EnsureQueued(ctx, newArtifact(t, fileID, hash))
		if err != nil {
			t.Fatal(err)
		}
		return row.ID
	}
	status := func(id string) string {
		t.Helper()
		var s string
		if err := pool.QueryRow(ctx, `SELECT status FROM download_artifacts WHERE id = $1`, id).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	deleteRequester := func(userID int, deviceID string) {
		t.Helper()
		if err := svc.Delete(ctx, userID, "profile-prep", deviceID, requesterDownloadID(t, pool, userID), catalog.AccessFilter{}); err != nil {
			t.Fatal(err)
		}
	}

	running := ensure("hash-abandon-running")
	if _, err := pool.Exec(ctx, `UPDATE download_artifacts SET status = 'running', attempts = 1,
		lease_owner = 'api-test', lease_expires_at = now() + interval '1 minute' WHERE id = $1`, running); err != nil {
		t.Fatal(err)
	}
	encodeCtx, stopEncode := context.WithCancel(ctx)
	defer stopEncode()
	untrack := m.trackLocalAttempt(running, stopEncode)
	defer untrack()
	runningUser, runningDevice := seedPreparationRequester(t, pool, fileID, running, StatusPreparing)

	queued := ensure("hash-abandon-queued")
	queuedUser, queuedDevice := seedPreparationRequester(t, pool, fileID, queued, StatusPreparing)

	shared := ensure("hash-abandon-shared")
	sharedUser, sharedDevice := seedPreparationRequester(t, pool, fileID, shared, StatusPreparing)
	linkRecoveryDownload(t, pool, fileID, shared, StatusPreparing)

	// Deleting the only download of a running job stops its encode.
	deleteRequester(runningUser, runningDevice)
	if encodeCtx.Err() == nil {
		t.Fatal("the encode of a job no download needs kept running")
	}
	if got := status(running); got != ArtifactExpired {
		t.Fatalf("running job after its last download was deleted = %q, want expired", got)
	}
	if ok, err := repo.Heartbeat(ctx, running, "api-test", time.Minute); err != nil || ok {
		t.Fatalf("Heartbeat of the stopped job = (%v, %v), want fenced", ok, err)
	}

	// A queued job no download needs is never started.
	deleteRequester(queuedUser, queuedDevice)
	if got := status(queued); got != ArtifactExpired {
		t.Fatalf("queued job after its last download was deleted = %q, want expired", got)
	}

	// A job another download still waits on keeps preparing.
	deleteRequester(sharedUser, sharedDevice)
	if got := status(shared); got != ArtifactQueued {
		t.Fatalf("shared job after one of its downloads was deleted = %q, want queued", got)
	}

	// A create that read the queued job before the delete stopped it links a
	// new download afterwards; confirming that link prepares the job again.
	var userID int
	if err := pool.QueryRow(ctx, `INSERT INTO users (username, role, download_allowed) VALUES ($1, 'user', true) RETURNING id`,
		fmt.Sprintf("abandon-late-%d", time.Now().UnixNano())).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	late := &Download{
		ID: fmt.Sprintf("abandon-late-%d", time.Now().UnixNano()), UserID: userID, MediaFileID: fileID,
		ContentID: fileContentID(t, pool, fileID), Kind: KindQueued, Status: StatusPreparing,
		Format: FormatTranscode, ArtifactID: queued, CreatedAt: time.Now(), UpdatedAt: time.Now(),
	}
	if err := m.downloads.Create(ctx, late); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, `DELETE FROM downloads WHERE id = $1`, late.ID)
		_, _ = pool.Exec(ctx, `DELETE FROM users WHERE id = $1`, userID)
	})
	confirmed, requeued, err := m.downloads.ConfirmArtifactLink(ctx, late)
	if err != nil {
		t.Fatal(err)
	}
	if !requeued || confirmed.Status != StatusPreparing || status(queued) != ArtifactQueued {
		t.Fatalf("late link = requeued %v, download %q, job %q; want the job queued again for a preparing download",
			requeued, confirmed.Status, status(queued))
	}

	// Asking for the stopped encode's file again queues it, but no worker
	// starts it while the stopped worker may still write its output path.
	if err := repo.Requeue(ctx, running); err != nil {
		t.Fatal(err)
	}
	if claimRunnable(t, repo, pool)[running] {
		t.Fatal("a requeued job was claimed while its stopped worker could still be running")
	}
}

func TestLateCompletionStopsItsPreparationDB(t *testing.T) {
	repo, pool, fileID := newArtifactTestRepo(t)
	ctx := context.Background()
	m := &ArtifactManager{repo: repo, downloads: NewRepository(pool), owner: "api-test"}
	svc := &Service{repo: m.downloads, artifacts: m}
	row, _, err := repo.EnsureQueued(ctx, newArtifact(t, fileID, "hash-late-completion"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE download_artifacts SET status = 'running', attempts = 1,
		lease_owner = 'api-test', lease_expires_at = now() + interval '1 minute' WHERE id = $1`, row.ID); err != nil {
		t.Fatal(err)
	}
	encodeCtx, stopEncode := context.WithCancel(ctx)
	defer stopEncode()
	untrack := m.trackLocalAttempt(row.ID, stopEncode)
	defer untrack()
	// Recovery reset this download to preparing, but the device already
	// holds the whole file and reports it complete.
	userID, deviceID := seedPreparationRequester(t, pool, fileID, row.ID, StatusPreparing)
	downloadID := requesterDownloadID(t, pool, userID)
	var revision int
	if err := pool.QueryRow(ctx, `SELECT revision FROM downloads WHERE id = $1`, downloadID).Scan(&revision); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ReportStatus(ctx, userID, "profile-prep", deviceID, downloadID,
		StatusEvent{Status: StatusCompleted, UpdatedAt: time.Now(), Revision: revision}); err != nil {
		t.Fatal(err)
	}
	var status string
	if err := pool.QueryRow(ctx, `SELECT status FROM download_artifacts WHERE id = $1`, row.ID).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if encodeCtx.Err() == nil || status != ArtifactExpired {
		t.Fatalf("job after its last download reported complete = %q, encode stopped %v; want expired and stopped",
			status, encodeCtx.Err() != nil)
	}

	// A worker elsewhere that wrote the whole file before its heartbeat
	// noticed is refused the ready transition and removes what it wrote.
	output := filepath.Join(t.TempDir(), "finished.mp4")
	if err := os.WriteFile(output, []byte("encoded"), 0o600); err != nil {
		t.Fatal(err)
	}
	m.removeCanceledLocalOutput(ctx, row.ID, PreparedArtifact{OutputPath: output})
	if _, err := os.Stat(output); !os.IsNotExist(err) {
		t.Fatalf("output of the retired job after its worker gave up: stat error %v, want removed", err)
	}
}

// claimRunnable claims every job a worker could start now, failing each one
// so the next claim moves on, and reports which were claimed.
func claimRunnable(t *testing.T, repo *ArtifactRepository, pool *pgxpool.Pool) map[string]bool {
	t.Helper()
	ctx := context.Background()
	claimed := map[string]bool{}
	for {
		claim, err := repo.ClaimNext(ctx, "worker-drain", time.Minute, nil)
		if errors.Is(err, ErrNoArtifactJob) {
			return claimed
		}
		if err != nil {
			t.Fatal(err)
		}
		claimed[claim.ID] = true
		if _, err := pool.Exec(ctx, `UPDATE download_artifacts SET status = 'failed', lease_owner = NULL WHERE id = $1`, claim.ID); err != nil {
			t.Fatal(err)
		}
	}
}

func TestClaimNextSkipsExhaustedExpiredLeaseDB(t *testing.T) {
	repo, pool, fileID := newArtifactTestRepo(t)
	ctx := t.Context()
	claimFirstAttempt := func(hash string, maxAttempts int) string {
		t.Helper()
		job := newArtifact(t, fileID, hash)
		job.MaxAttempts = maxAttempts
		row, _, err := repo.EnsureQueued(ctx, job)
		if err != nil {
			t.Fatal(err)
		}
		claim, err := repo.ClaimNext(ctx, "worker-a", time.Minute, nil)
		if err != nil || claim.ID != row.ID || claim.Attempts != 1 {
			t.Fatalf("first claim = (%+v, %v), want job %s at attempt 1", claim, err, row.ID)
		}
		return row.ID
	}
	exhausted := claimFirstAttempt("hash-exhausted-lease", 1)
	eligible := claimFirstAttempt("hash-eligible-lease", 2)
	linkRecoveryDownload(t, pool, fileID, exhausted, StatusPreparing)
	if _, err := pool.Exec(ctx, `UPDATE download_artifacts
		SET lease_expires_at = now() - interval '1 minute'
		WHERE id IN ($1, $2)`, exhausted, eligible); err != nil {
		t.Fatal(err)
	}

	claim, err := repo.ClaimNext(ctx, "worker-b", time.Minute, nil)
	if err != nil || claim.ID != eligible || claim.Attempts != 2 {
		t.Fatalf("expired lease claim = (%+v, %v), want job %s at attempt 2", claim, err, eligible)
	}
	if claim, err := repo.ClaimNext(ctx, "worker-b", time.Minute, nil); !errors.Is(err, ErrNoArtifactJob) {
		t.Fatalf("claim with only the exhausted lease left = (%+v, %v), want ErrNoArtifactJob", claim, err)
	}

	manager := &ArtifactManager{repo: repo, downloads: NewRepository(pool)}
	manager.recoverQueueState(ctx)
	const failure = "exceeded max attempts after lease expiry"
	job, err := repo.GetByID(ctx, exhausted)
	if err != nil {
		t.Fatal(err)
	}
	if job.Status != ArtifactFailed || job.Attempts != 1 || job.LeaseOwner != "" || job.LeaseExpiresAt != nil || job.ErrorMessage != failure {
		t.Fatalf("recovered job = %+v, want failed at attempt 1 with its lease cleared", job)
	}
	var status, message string
	if err := pool.QueryRow(ctx, `SELECT status, error_message FROM downloads WHERE artifact_id = $1`, exhausted).Scan(&status, &message); err != nil {
		t.Fatal(err)
	}
	if status != StatusFailed || message != failure {
		t.Fatalf("linked download = (%q, %q), want failed with %q", status, message, failure)
	}
}

func TestStaleAbandonedPreparationsAreRetiredNotClaimedDB(t *testing.T) {
	repo, pool, fileID := newArtifactTestRepo(t)
	ctx := context.Background()
	m := &ArtifactManager{repo: repo, downloads: NewRepository(pool), owner: "api-test"}
	ensure := func(hash, set string) string {
		t.Helper()
		row, _, err := repo.EnsureQueued(ctx, newArtifact(t, fileID, hash))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `UPDATE download_artifacts SET last_used_at = now() - interval '1 hour'`+set+` WHERE id = $1`, row.ID); err != nil {
			t.Fatal(err)
		}
		return row.ID
	}
	status := func(id string) string {
		t.Helper()
		var s string
		if err := pool.QueryRow(ctx, `SELECT status FROM download_artifacts WHERE id = $1`, id).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	// Jobs whose downloads were removed by a path that did not stop them, or
	// before this check existed: one queued, one whose worker died mid-encode.
	orphanQueued := ensure("hash-stale-orphan-queued", "")
	orphanRunning := ensure("hash-stale-orphan-running",
		`, status = 'audio_v2_running', audio_recipe_version = '4', attempts = 1, lease_owner = 'gone', lease_expires_at = now() - interval '1 minute'`)
	needed := ensure("hash-stale-needed", "")
	linkRecoveryDownload(t, pool, fileID, needed, StatusPreparing)
	// A job a create queued moments ago, before inserting its download.
	fresh, _, err := repo.EnsureQueued(ctx, newArtifact(t, fileID, "hash-stale-fresh"))
	if err != nil {
		t.Fatal(err)
	}

	// A file prepared long ago and since expired, which a create has just
	// asked for again, before inserting its download.
	reasked := ensure("hash-stale-reasked", `, status = 'expired'`)
	if err := repo.Requeue(ctx, reasked); err != nil {
		t.Fatal(err)
	}
	// A job whose last download went while this replica encodes it: its
	// next heartbeat stops it, without waiting for a preparation run.
	orphanLocal := ensure("hash-stale-orphan-local",
		`, status = 'running', attempts = 1, lease_owner = 'api-test', lease_expires_at = now() + interval '1 minute'`)
	if ok, err := repo.Heartbeat(ctx, orphanLocal, "api-test", time.Minute); err != nil || ok {
		t.Fatalf("Heartbeat of a job no download needs = (%v, %v), want fenced", ok, err)
	}

	// No worker starts an abandoned job.
	claimed := claimRunnable(t, repo, pool)
	if claimed[orphanQueued] || claimed[orphanRunning] || !claimed[needed] || !claimed[fresh.ID] || !claimed[reasked] {
		t.Fatalf("claimed %v; want the needed, the fresh and the re-asked job, not the abandoned ones", claimed)
	}

	// The preparation run retires them.
	if _, err := pool.Exec(ctx, `UPDATE download_artifacts SET status = 'queued' WHERE id = ANY($1)`, []string{needed, fresh.ID}); err != nil {
		t.Fatal(err)
	}
	m.recoverQueueState(ctx)
	for id, want := range map[string]string{
		orphanQueued: ArtifactExpired, orphanRunning: ArtifactExpired, needed: ArtifactQueued, fresh.ID: ArtifactQueued,
	} {
		if got := status(id); got != want {
			t.Fatalf("job %s after the preparation run = %q, want %q", id, got, want)
		}
	}
}
