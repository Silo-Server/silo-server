package downloads

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/downloadprepare"
	"github.com/Silo-Server/silo-server/internal/idgen"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/tonemap"
)

func newArtifactTestRepo(t *testing.T) (*ArtifactRepository, *pgxpool.Pool, int) {
	t.Helper()
	pool := newDownloadsTestPool(t)
	ctx := context.Background()
	var present *string
	if err := pool.QueryRow(ctx, `SELECT to_regclass('public.download_artifacts')::text`).Scan(&present); err != nil {
		t.Fatalf("check download_artifacts: %v", err)
	}
	if present == nil {
		t.Skip("download_artifacts migration has not been applied")
	}
	if err := pool.QueryRow(ctx, `SELECT to_regclass('public.download_artifact_orphans')::text`).Scan(&present); err != nil {
		t.Fatalf("check download_artifact_orphans: %v", err)
	}
	if present == nil {
		t.Skip("download_artifact_orphans migration has not been applied")
	}

	suffix := time.Now().UnixNano()
	var folderID int
	if err := pool.QueryRow(ctx,
		`INSERT INTO media_folders (type, name) VALUES ('movies', $1) RETURNING id`,
		fmt.Sprintf("Artifacts Test %d", suffix),
	).Scan(&folderID); err != nil {
		t.Fatalf("seed folder: %v", err)
	}
	var fileID int
	if err := pool.QueryRow(ctx,
		`INSERT INTO media_files (media_folder_id, file_path, content_id) VALUES ($1, $2, $3) RETURNING id`,
		folderID, fmt.Sprintf("/tmp/artifact-%d.mkv", suffix), fmt.Sprintf("artifact-content-%d", suffix),
	).Scan(&fileID); err != nil {
		t.Fatalf("seed media file: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, `DELETE FROM download_artifacts WHERE media_file_id = $1`, fileID)
		_, _ = pool.Exec(ctx, `DELETE FROM media_files WHERE id = $1`, fileID)
		_, _ = pool.Exec(ctx, `DELETE FROM media_folders WHERE id = $1`, folderID)
	})
	return NewArtifactRepository(pool), pool, fileID
}

// fileContentID returns the title fileID is linked to, which a download of
// the file names.
func fileContentID(t *testing.T, pool *pgxpool.Pool, fileID int) string {
	t.Helper()
	var contentID string
	if err := pool.QueryRow(context.Background(), `SELECT content_id FROM media_files WHERE id = $1`, fileID).Scan(&contentID); err != nil {
		t.Fatalf("read file title: %v", err)
	}
	return contentID
}

func newArtifact(t *testing.T, fileID int, hash string) *Artifact {
	t.Helper()
	id, err := idgen.NextID()
	if err != nil {
		t.Fatalf("id: %v", err)
	}
	return &Artifact{
		ID: id, MediaFileID: fileID, Format: "transcode", ParamsHash: hash,
		Container: "mp4", CodecVideo: "h264", CodecAudio: "aac", Resolution: "1080p",
		AudioTrackIndex: -1, OutputPath: "/tmp/" + id + ".mp4", MaxAttempts: 3,
	}
}

func remoteOrphansForArtifact(orphans []RemoteArtifactOrphan, artifactID string) []RemoteArtifactOrphan {
	filtered := make([]RemoteArtifactOrphan, 0, 1)
	for _, orphan := range orphans {
		if orphan.DownloadArtifactID == artifactID {
			filtered = append(filtered, orphan)
		}
	}
	return filtered
}

func TestArtifactEnsureQueuedRoundTripsToneMapRecipe(t *testing.T) {
	for _, kind := range tonemap.AllSourceKinds() {
		t.Run(string(kind), func(t *testing.T) {
			assertArtifactToneMapRecipeRoundTrips(t, kind)
		})
	}
}

// assertArtifactToneMapRecipeRoundTrips proves the download_artifacts recipe
// constraint accepts a tone-map source kind and that every field survives.
func assertArtifactToneMapRecipeRoundTrips(t *testing.T, kind tonemap.SourceKind) {
	t.Helper()
	repo, _, fileID := newArtifactTestRepo(t)
	ctx := context.Background()
	artifact := newArtifact(t, fileID, "hash-tone-map-round-trip-"+string(kind))
	artifact.ToneMapPolicy = tonemap.PolicyHardwareThenSoftware
	artifact.ToneMapMode = tonemap.ModeHardware
	artifact.ToneMapSourceKind = kind
	wantRecipeVersion := playback.TransformationHDRToSDRToneMapRecipeVersionV3
	wantSourceRevision := tonemap.SourceRevision{MediaFileID: fileID, FileSize: 100, StreamSignature: "video"}.Encode()
	artifact.ToneMapRecipeVersion = wantRecipeVersion
	artifact.ToneMapSourceRevision = wantSourceRevision

	returned, created, err := repo.EnsureQueued(ctx, artifact)
	if err != nil || !created {
		t.Fatalf("EnsureQueued = (%+v, created=%v, %v), want new tone-mapped artifact", returned, created, err)
	}
	assertToneMapRecipe := func(name string, got *Artifact) {
		t.Helper()
		if got.ToneMapPolicy != tonemap.PolicyHardwareThenSoftware || got.ToneMapMode != tonemap.ModeHardware || got.ToneMapSourceKind != kind || got.ToneMapRecipeVersion != wantRecipeVersion || got.ToneMapSourceRevision != wantSourceRevision {
			t.Fatalf("%s tone-map recipe = policy %q mode %q source %q version %q revision %q; want version %q revision %q", name, got.ToneMapPolicy, got.ToneMapMode, got.ToneMapSourceKind, got.ToneMapRecipeVersion, got.ToneMapSourceRevision, wantRecipeVersion, wantSourceRevision)
		}
	}
	assertToneMapRecipe("returned", returned)
	persisted, err := repo.GetByID(ctx, returned.ID)
	if err != nil {
		t.Fatal(err)
	}
	assertToneMapRecipe("persisted", persisted)
}

func TestArtifactRecoveryDeletesWrongSizedRemoteBeforeRequeue(t *testing.T) {
	repo, pool, fileID := newArtifactTestRepo(t)
	ctx := context.Background()
	row, _, err := repo.EnsureQueued(ctx, newArtifact(t, fileID, "hash-remote-size-mismatch"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.ClaimNext(ctx, "worker", time.Minute, nil); err != nil {
		t.Fatal(err)
	}
	if applied, err := repo.MarkReady(ctx, row.ID, "worker", row.OutputPath, 17, "http://transcode", "host-a", "artifact-truncated", 4242, nil); err != nil || !applied {
		t.Fatalf("MarkReady = (%v, %v)", applied, err)
	}

	preparer := &lifecycleTestPreparer{stat: downloadprepare.Result{ArtifactID: "artifact-truncated", FileSize: 42}}
	manager := &ArtifactManager{
		repo:      repo,
		downloads: NewRepository(pool),
		preparer:  preparer,
	}
	manager.recoverReadyArtifacts(ctx)

	got, err := repo.GetByID(ctx, row.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != ArtifactQueued || got.OriginArtifactID != "" {
		t.Fatalf("recovered artifact = %+v, want queued without remote locator", got)
	}
	orphans, err := repo.ListRemoteOrphansDue(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	orphans = remoteOrphansForArtifact(orphans, row.ID)
	if len(orphans) != 1 || orphans[0].OriginNodeID != 17 || orphans[0].OriginArtifactID != "artifact-truncated" {
		t.Fatalf("remote cleanup queue = %+v", orphans)
	}
	if preparer.deleted != "artifact-truncated" {
		t.Fatalf("deleted remote artifact = %q, want artifact-truncated", preparer.deleted)
	}
	t.Cleanup(func() { _ = repo.DeleteRemoteOrphan(ctx, orphans[0].ID) })
}

type blockingTestPreparer struct {
	blockPath      string
	blockedStarted chan struct{}
	releaseBlocker chan struct{}
	startOnce      sync.Once
}

func (p *blockingTestPreparer) SetStorageGate(func(int) bool) {}

func (p *blockingTestPreparer) PrepareFile(ctx context.Context, _ string, _ playback.TranscodeOpts, outputPath string) (PreparedArtifact, error) {
	if outputPath == p.blockPath {
		p.startOnce.Do(func() { close(p.blockedStarted) })
		select {
		case <-p.releaseBlocker:
		case <-ctx.Done():
			return PreparedArtifact{}, ctx.Err()
		}
	}
	if err := os.WriteFile(outputPath, []byte("ok"), 0o600); err != nil {
		return PreparedArtifact{}, err
	}
	return PreparedArtifact{OutputPath: outputPath, FileSize: 2}, nil
}

type busyMaintenanceScenario struct {
	oldID     string
	oldPath   string
	missingID string
}

func seedPreRunBusyArtifacts(t *testing.T, ctx context.Context, repo *ArtifactRepository, pool *pgxpool.Pool, fileID int, dir string) busyMaintenanceScenario {
	t.Helper()
	seedReady := func(hash, path string, age string) *Artifact {
		t.Helper()
		a := newArtifact(t, fileID, hash)
		a.OutputPath = path
		row, _, err := repo.EnsureQueued(ctx, a)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx,
			`UPDATE download_artifacts SET status = 'ready', file_size = 100, completed_at = now() - $2::interval, last_used_at = now() - $2::interval WHERE id = $1`,
			row.ID, age,
		); err != nil {
			t.Fatal(err)
		}
		return row
	}

	// Old unreferenced ready file -> cache expiry removes its row and file.
	oldPath := filepath.Join(dir, "old.mp4")
	if err := os.WriteFile(oldPath, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	oldArtifact := seedReady("hash-busy-old", oldPath, "2 hours")
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM download_storage_events WHERE artifact_id = $1`, oldArtifact.ID)
	})

	// Ready file missing on disk with an active download -> recoverReadyArtifacts requeues it.
	missingPath := filepath.Join(dir, "missing.mp4")
	missingArtifact := seedReady("hash-busy-missing", missingPath, "0 seconds")
	linkRecoveryDownload(t, pool, fileID, missingArtifact.ID, StatusReady)

	return busyMaintenanceScenario{
		oldID:     oldArtifact.ID,
		oldPath:   oldPath,
		missingID: missingArtifact.ID,
	}
}

func seedInFlightBusyArtifacts(t *testing.T, ctx context.Context, repo *ArtifactRepository, pool *pgxpool.Pool, fileID int, dir string) (overBudgetID, expiredID string) {
	t.Helper()
	// Over-budget ready file + stranded preparing download -> reconcile + NodeStorageFull.
	readyPath := filepath.Join(dir, "ready.mp4")
	if err := os.WriteFile(readyPath, []byte("ready"), 0o600); err != nil {
		t.Fatal(err)
	}
	overBudget := newArtifact(t, fileID, "hash-busy-overbudget")
	overBudget.OutputPath = readyPath
	overBudget, _, err := repo.EnsureQueued(ctx, overBudget)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx,
		`UPDATE download_artifacts SET status = 'ready', file_size = 600, completed_at = now(), last_used_at = now() WHERE id = $1`,
		overBudget.ID,
	); err != nil {
		t.Fatal(err)
	}
	linkRecoveryDownload(t, pool, fileID, overBudget.ID, StatusPreparing)

	// Running job with an expired lease -> reclaimed while the single encode slot is busy.
	expiredLease := newArtifact(t, fileID, "hash-busy-expired-lease")
	expiredLease.OutputPath = filepath.Join(dir, "reclaimed.mp4")
	expiredLease, _, err = repo.EnsureQueued(ctx, expiredLease)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx,
		`UPDATE download_artifacts SET status = 'running', attempts = 1, lease_owner = 'dead-node', lease_expires_at = now() - interval '1 minute' WHERE id = $1`,
		expiredLease.ID,
	); err != nil {
		t.Fatal(err)
	}
	linkRecoveryDownload(t, pool, fileID, expiredLease.ID, StatusPreparing)
	return overBudget.ID, expiredLease.ID
}

// TestRunOnceMaintainsStorageAndRecoversQueueWhileBusyDB proves that queue
// recovery, ready-artifact recovery, storage expiry, and NodeStorageFull
// updates all run during an active preparation pass instead of waiting for the
// pass to end.
func TestRunOnceMaintainsStorageAndRecoversQueueWhileBusyDB(t *testing.T) {
	repo, pool, fileID := newArtifactTestRepo(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	dir := t.TempDir()
	owner := fmt.Sprintf("busy-maint-%d", time.Now().UnixNano())
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM download_storage_samples WHERE reporter = $1`, owner)
	})

	pre := seedPreRunBusyArtifacts(t, ctx, repo, pool, fileID, dir)
	blocker := newArtifact(t, fileID, "hash-busy-blocker")
	blocker.OutputPath = filepath.Join(dir, "blocker.mp4")
	blocker, _, err := repo.EnsureQueued(ctx, blocker)
	if err != nil {
		t.Fatal(err)
	}
	linkRecoveryDownload(t, pool, fileID, blocker.ID, StatusPreparing)

	preparer := &blockingTestPreparer{
		blockPath:      blocker.OutputPath,
		blockedStarted: make(chan struct{}),
		releaseBlocker: make(chan struct{}),
	}
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(preparer.releaseBlocker) }) }
	defer release()

	cfg := &config.Config{
		Download: config.DownloadConfig{
			ArtifactDir:           dir,
			ArtifactMaxBytes:      500,
			ArtifactCacheHours:    1,
			MaxConcurrentPrepares: 1,
		},
	}
	manager := NewArtifactManager(
		repo, NewRepository(pool),
		&createFileResolver{single: &models.MediaFile{ID: fileID, FilePath: "/tmp/source.mkv"}},
		preparer, owner, func() *config.Config { return cfg }, nil,
	)
	manager.busyMaintenanceInterval = 20 * time.Millisecond

	runDone := make(chan error, 1)
	go func() { runDone <- manager.RunOnce(ctx) }()
	select {
	case <-preparer.blockedStarted:
	case <-ctx.Done():
		t.Fatal("blocker encode did not start")
	}
	if manager.NodeStorageFull(0) {
		t.Fatal("NodeStorageFull(0) = true before over-budget artifact was seeded")
	}

	overBudgetID, expiredID := seedInFlightBusyArtifacts(t, ctx, repo, pool, fileID, dir)

	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		var strandedStatus, missingDownloadStatus string
		_ = pool.QueryRow(ctx, `SELECT status FROM downloads WHERE artifact_id = $1`, overBudgetID).Scan(&strandedStatus)
		_ = pool.QueryRow(ctx, `SELECT status FROM downloads WHERE artifact_id = $1`, pre.missingID).Scan(&missingDownloadStatus)
		oldRow, _ := repo.GetByID(ctx, pre.oldID)
		reclaimedRow, _ := repo.GetByID(ctx, expiredID)
		missingRow, _ := repo.GetByID(ctx, pre.missingID)
		_, oldStatErr := os.Stat(pre.oldPath)
		if strandedStatus == StatusReady &&
			manager.NodeStorageFull(0) &&
			oldRow != nil && oldRow.Status == ArtifactExpired && errors.Is(oldStatErr, os.ErrNotExist) &&
			reclaimedRow != nil && reclaimedRow.Status == ArtifactQueued && reclaimedRow.LeaseOwner == "" &&
			missingRow != nil && missingRow.Status == ArtifactQueued && missingDownloadStatus == StatusPreparing {
			break
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			t.Fatalf("busy maintenance did not complete while encode was running: stranded=%q full=%v old=%+v oldStat=%v reclaimed=%+v missing=%+v missingDl=%q",
				strandedStatus, manager.NodeStorageFull(0), oldRow, oldStatErr, reclaimedRow, missingRow, missingDownloadStatus)
		}
	}

	release()
	if err := <-runDone; err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	for _, id := range []string{expiredID, pre.missingID} {
		got, err := repo.GetByID(ctx, id)
		if err != nil || got.Status != ArtifactReady {
			t.Fatalf("recovered artifact %s after RunOnce = (%+v, %v), want ready", id, got, err)
		}
	}
}
