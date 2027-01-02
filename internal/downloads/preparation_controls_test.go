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
	"testing/synctest"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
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
	// Two jobs whose workers died: one on its last attempt, one before it.
	expired := func(hash string, attempts int) string {
		t.Helper()
		row, _, err := repo.EnsureQueued(ctx, newArtifact(t, fileID, hash))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `UPDATE download_artifacts SET status = 'running', attempts = $2,
			lease_owner = 'gone', lease_expires_at = now() - interval '1 minute' WHERE id = $1`, row.ID, attempts); err != nil {
			t.Fatal(err)
		}
		return row.ID
	}
	exhausted := expired("hash-lease-exhausted", 3)
	eligible := expired("hash-lease-eligible", 2)
	linkRecoveryDownload(t, pool, fileID, exhausted, StatusPreparing)

	if claimed := claimRunnable(t, repo, pool); claimed[exhausted] || !claimed[eligible] {
		t.Fatalf("claimed %v, want only the job with an attempt left", claimed)
	}

	// A drain fails the job itself, because queue recovery waits for the pass
	// to end, but never one its own worker is still encoding.
	if ids, _, err := repo.FailExhaustedLeases(ctx, []string{exhausted}); err != nil || len(ids) != 0 {
		t.Fatalf("failed %v (%v), want the caller's own job left alone", ids, err)
	}
	m := &ArtifactManager{repo: repo, downloads: NewRepository(pool), owner: "api-test"}
	if err := m.drain(ctx); err != nil {
		t.Fatal(err)
	}
	var job, download string
	if err := pool.QueryRow(ctx, `SELECT a.status, d.status FROM download_artifacts a
		JOIN downloads d ON d.artifact_id = a.id WHERE a.id = $1`, exhausted).Scan(&job, &download); err != nil {
		t.Fatal(err)
	}
	if job != ArtifactFailed || download != StatusFailed {
		t.Fatalf("after a drain: job %q, download %q, want both failed", job, download)
	}

	// A create that read the job before it failed links its download after:
	// nothing else in a busy pass would notice, so the link starts the job again.
	linkRecoveryDownload(t, pool, fileID, exhausted, StatusPreparing)
	late := &Download{ArtifactID: exhausted}
	if err := pool.QueryRow(ctx, `SELECT id FROM downloads WHERE artifact_id = $1 AND status = 'preparing'`, exhausted).Scan(&late.ID); err != nil {
		t.Fatal(err)
	}
	if _, requeued, err := m.downloads.ConfirmArtifactLink(ctx, late); err != nil || !requeued {
		t.Fatalf("late link requeued = (%v, %v), want the job queued again", requeued, err)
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

// heldPreparer holds its encode until release closes.
type heldPreparer struct {
	started func()
	release chan struct{}
}

func (p heldPreparer) PrepareFile(ctx context.Context, _ string, _ playback.TranscodeOpts, out string) (PreparedArtifact, error) {
	p.started()
	select {
	case <-p.release:
		return PreparedArtifact{OutputPath: out, FileSize: 1}, nil
	case <-ctx.Done():
		return PreparedArtifact{}, ctx.Err()
	}
}

type oneFileResolver struct {
	FileResolver
	file *models.MediaFile
}

func (r oneFileResolver) GetByID(context.Context, int) (*models.MediaFile, error) {
	return r.file, nil
}

// One long encode fills the pool. Maintenance must not wait for it to end, and
// must not take the job from it when its lease lapsed, as it does when a
// database outage outlasts the heartbeats.
func TestMaintenanceRunsBesideALongEncodeDB(t *testing.T) {
	repo, pool, fileID := newArtifactTestRepo(t)
	dir := t.TempDir()
	seed := func(hash, set string) string {
		t.Helper()
		a := newArtifact(t, fileID, hash)
		a.OutputPath = filepath.Join(dir, a.ID+".mp4")
		if _, _, err := repo.EnsureQueued(t.Context(), a); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(t.Context(), `UPDATE download_artifacts SET `+set+` WHERE id = $1`, a.ID); err != nil {
			t.Fatal(err)
		}
		return a.ID
	}
	long := seed("hash-busy-long", `created_at = '1990-01-01'`)
	linkRecoveryDownload(t, pool, fileID, long, StatusPreparing)
	stranded := seed("hash-busy-stranded", `status = 'ready'`)
	linkRecoveryDownload(t, pool, fileID, stranded, StatusPreparing)
	unused := seed("hash-busy-unused", `status = 'ready', last_used_at = '1990-01-01'`)
	for _, id := range []string{stranded, unused} {
		if err := os.WriteFile(filepath.Join(dir, id+".mp4"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	synctest.Test(t, func(t *testing.T) {
		pool := newDownloadsTestPool(t)
		statuses := func(id string) (job, download string) {
			t.Helper()
			if err := pool.QueryRow(t.Context(), `SELECT a.status, COALESCE(d.status, '') FROM download_artifacts a
				LEFT JOIN downloads d ON d.artifact_id = a.id WHERE a.id = $1`, id).Scan(&job, &download); err != nil {
				t.Fatal(err)
			}
			return job, download
		}
		started := make(chan struct{})
		encode := heldPreparer{started: sync.OnceFunc(func() { close(started) }), release: make(chan struct{})}
		cfg := &config.Config{Download: config.DownloadConfig{ArtifactDir: dir, MaxConcurrentPrepares: 1}}
		m := NewArtifactManager(NewArtifactRepository(pool), NewRepository(pool), oneFileResolver{file: &models.MediaFile{ID: fileID}},
			encode, "api-test", func() *config.Config { return cfg }, nil)
		drained := make(chan error, 1)
		go func() { drained <- m.drain(t.Context()) }()
		<-started
		if _, err := pool.Exec(t.Context(), `UPDATE download_artifacts
			SET attempts = max_attempts, lease_expires_at = now() - interval '1 second' WHERE id = $1`, long); err != nil {
			t.Fatal(err)
		}
		time.Sleep(busyMaintenanceInterval + time.Second) //nolint:forbidigo // synctest fake clock
		synctest.Wait()

		if _, download := statuses(stranded); download != StatusReady {
			t.Errorf("download of a finished file is %q during the encode, want ready", download)
		}
		if job, _ := statuses(unused); job != ArtifactExpired {
			t.Errorf("file unused past the cache period is %q during the encode, want expired", job)
		}
		if _, err := os.Stat(filepath.Join(dir, unused+".mp4")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("expired file is still on disk during the encode: %v", err)
		}
		close(encode.release)
		if err := <-drained; err != nil {
			t.Fatal(err)
		}
		if job, download := statuses(long); job != ArtifactReady || download != StatusReady {
			t.Errorf("long encode finished as job %q, download %q, want both ready", job, download)
		}
	})
}

// Clean-up marks a server file expired before it removes it. A request in
// between must not start encoding to the path that is about to be removed.
func TestExpiredPathIsNotClaimedUntilItsFileIsRemovedDB(t *testing.T) {
	repo, pool, fileID := newArtifactTestRepo(t)
	ctx := t.Context()
	a, _, err := repo.EnsureQueued(ctx, newArtifact(t, fileID, "hash-expired-path"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE download_artifacts SET status = 'ready', last_used_at = now() - interval '1 day' WHERE id = $1`, a.ID); err != nil {
		t.Fatal(err)
	}
	if expired, err := repo.ExpireReady(ctx, a, time.Minute); err != nil || !expired {
		t.Fatalf("ExpireReady = (%v, %v), want expired", expired, err)
	}
	if err := repo.Requeue(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	// Pausing and resuming the job must not let it start sooner.
	if _, err := repo.PausePreparations(ctx, []string{a.ID}, pauseClaimGrace); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.ResumePreparations(ctx, []string{a.ID}); err != nil {
		t.Fatal(err)
	}
	if claimed := claimRunnable(t, repo, pool); claimed[a.ID] {
		t.Fatal("claimed the job while its old file was still to be removed")
	}
	if err := repo.ReleaseExpiredPath(ctx, a); err != nil {
		t.Fatal(err)
	}
	if claimed := claimRunnable(t, repo, pool); !claimed[a.ID] {
		t.Fatal("job not claimable after its old file was removed")
	}
}

// The missing-file check runs beside encodes, so the file it found missing can
// have been prepared again, or its download settled, before it acts.
func TestMissingFileRecoveryDoesNotUndoANewerPreparationDB(t *testing.T) {
	repo, pool, fileID := newArtifactTestRepo(t)
	ctx := t.Context()
	checked, _, err := repo.EnsureQueued(ctx, newArtifact(t, fileID, "hash-recovery-stale"))
	if err != nil {
		t.Fatal(err)
	}
	linkRecoveryDownload(t, pool, fileID, checked.ID, StatusPreparing)
	prepare := func() {
		t.Helper()
		if _, err := pool.Exec(ctx, `UPDATE download_artifacts SET status = 'ready', completed_at = clock_timestamp() WHERE id = $1`, checked.ID); err != nil {
			t.Fatal(err)
		}
	}
	prepare()
	if checked, err = repo.GetByID(ctx, checked.ID); err != nil {
		t.Fatal(err)
	}
	prepare()
	if _, result, err := repo.RecoverMissing(ctx, checked, time.Minute); err != nil || result != artifactUnchanged {
		t.Fatalf("recovery of a file prepared again since = (%v, %v), want unchanged", result, err)
	}

	if checked, err = repo.GetByID(ctx, checked.ID); err != nil {
		t.Fatal(err)
	}
	if _, result, err := repo.RecoverMissing(ctx, checked, time.Minute); err != nil || result != artifactRequeued {
		t.Fatalf("recovery of the missing file = (%v, %v), want requeued", result, err)
	}
	// The worker that prepared the missing file settles its downloads last.
	if ready, err := NewRepository(pool).MarkLinkedDownloadsReady(ctx, checked.ID, 1); err != nil || len(ready) != 0 {
		t.Fatalf("%d downloads marked ready (%v) while their file is queued again", len(ready), err)
	}
}
