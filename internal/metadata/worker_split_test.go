package metadata

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/scanner"
)

type relinkRecordingLibraryRepo struct {
	*fakeLibraryRepo
	folderID   int
	contentIDs []string
}

func (r *relinkRecordingLibraryRepo) ReconcileRelinkedItems(_ context.Context, folderID int, contentIDs []string) (int, int, []string, error) {
	r.folderID = folderID
	r.contentIDs = append([]string(nil), contentIDs...)
	return len(contentIDs), 0, nil, nil
}

func newSplitWorkerHarness(t *testing.T, files ...*models.MediaFile) (*testHarness, *fakeSeriesQueueRepo, *MatchWorker) {
	t.Helper()
	h := newTestHarness()
	h.service.folderRepo = &fakeWorkerFolderRepo{
		folders: map[int]*models.MediaFolder{10: {ID: 10, Type: "series", Enabled: true}},
	}
	h.fileRepo.setGroupFiles(10, 1, "v1|series|example_show|2024", files...)
	h.service.hooks.ensureSeriesEpisodeLinks = func(context.Context, string) error { return nil }
	queueRepo := newFakeSeriesQueueRepo(models.SeriesRootMatchJob{
		MediaFolderID:     10,
		ObservedRootPath:  "/media/shows/Example Show",
		SampleFilePath:    files[0].FilePath,
		ObservedFileCount: len(files),
	})
	worker := NewMatchWorker(h.service, h.fileRepo, 1, 10, 0)
	worker.SetSeriesRootClaimer(queueRepo, true)
	return h, queueRepo, worker
}

func splitWorkerFile(id int, name, contentID string) *models.MediaFile {
	return &models.MediaFile{
		ID:               id,
		MediaFolderID:    10,
		ContentID:        contentID,
		FilePath:         "/media/shows/Example Show/Season 01/" + name,
		ObservedRootPath: "/media/shows/Example Show",
		GroupKeyVersion:  1,
		ContentGroupKey:  "v1|series|example_show|2024",
		BaseTitle:        "Example Show",
		BaseType:         "series",
	}
}

// A pinned result is an unmatched split target that automatic matching must
// leave alone. The queue row completes instead of recording a match failure.
func TestProcessSeriesRootCompletesPinnedSplitTarget(t *testing.T) {
	h, queueRepo, worker := newSplitWorkerHarness(t, splitWorkerFile(1, "Example.Show.S01E01.mkv", ""))
	h.service.hooks.createOrFindSkeleton = func(context.Context, *models.MediaFile, int) (*skeletonResult, error) {
		return &skeletonResult{ContentID: "local-split-target", IsNew: true, ItemStatus: "unmatched", Type: "series"}, nil
	}
	h.service.hooks.process = func(_ context.Context, req ProcessRequest) (*ProcessResult, error) {
		return &ProcessResult{ContentID: req.ContentID, Pinned: true}, nil
	}

	processed, err := worker.ProcessAllByFolderAndPathPrefix(context.Background(), 10, "/media/shows/Example Show", time.Time{})
	if err != nil {
		t.Fatalf("ProcessAllByFolderAndPathPrefix: %v", err)
	}
	if processed != 1 {
		t.Fatalf("processed = %d, want 1", processed)
	}
	if _, ok := queueRepo.deleted["10:/media/shows/Example Show"]; !ok {
		t.Fatal("pinned split target left its queue row behind")
	}
	if msg := queueRepo.errors["10:/media/shows/Example Show"]; msg != "" {
		t.Fatalf("pinned split target recorded a match failure: %q", msg)
	}
}

// Relinking a root to a new item hands the items its files used to belong to
// to the reconciler, so their stale memberships do not wait for a full scan.
func TestProcessSeriesRootReconcilesItemsReplacedByRelink(t *testing.T) {
	h, _, worker := newSplitWorkerHarness(t,
		splitWorkerFile(1, "Example.Show.S01E01.mkv", "old-series"),
		splitWorkerFile(2, "Example.Show.S01E02.mkv", ""),
	)
	recorder := &relinkRecordingLibraryRepo{fakeLibraryRepo: newFakeLibraryRepo()}
	h.service.libraryRepo = recorder
	h.service.hooks.createOrFindSkeleton = func(context.Context, *models.MediaFile, int) (*skeletonResult, error) {
		return &skeletonResult{ContentID: "new-series", IsNew: true, ItemStatus: "pending", Type: "series"}, nil
	}
	h.service.hooks.process = func(_ context.Context, req ProcessRequest) (*ProcessResult, error) {
		return &ProcessResult{ContentID: req.ContentID, Updated: true}, nil
	}

	if _, err := worker.ProcessAllByFolderAndPathPrefix(context.Background(), 10, "/media/shows/Example Show", time.Time{}); err != nil {
		t.Fatalf("ProcessAllByFolderAndPathPrefix: %v", err)
	}
	if recorder.folderID != 10 || !slices.Equal(recorder.contentIDs, []string{"old-series"}) {
		t.Fatalf("reconciled folder %d items %q, want folder 10 items [old-series]", recorder.folderID, recorder.contentIDs)
	}
}

func TestProcessSeriesRootRepairsSplitAfterRejectionDB(t *testing.T) {
	t.Run("parked", func(t *testing.T) { checkRejectedSplit(t, false, true) })
	t.Run("matched files", func(t *testing.T) { checkRejectedSplit(t, false, false) })
	t.Run("new arrival", func(t *testing.T) { checkRejectedSplit(t, true, false) })
}

func checkRejectedSplit(t *testing.T, arrival, parked bool) {
	ctx := t.Context()
	pool := chainBuiltinTestPool(t)
	folder := insertTestFolder(t, pool, "series")
	first, _, _ := insertRenumberTestSeries(t, pool, 500_000_000, "Orchard")
	other, tvdb, _ := insertRenumberTestSeries(t, pool, 600_000_000, "Split")
	root := "/tv/" + first + "/Orchard"
	if _, err := pool.Exec(ctx, "UPDATE media_items SET status = 'unmatched' WHERE content_id = $1", first); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO media_files (media_folder_id, file_path, observed_root_path, file_size, content_id, season_number, episode_number)
		VALUES ($1, $2 || '/S01E01.mkv', $2, 1024, $3, 1, 1),
		       ($1, $2 || '/S01E02.mkv', $2, 1024, $4, 1, 2)`, folder, root, first, other); err != nil {
		t.Fatal(err)
	}
	if arrival {
		seedSeriesRootScopeFiles(t, pool, folder, []seriesRootScopeFile{{root, "S01E03.mkv"}})
		if _, err := pool.Exec(ctx, `
			INSERT INTO media_identity_overrides (media_folder_id, scope, file_path, forced_tvdb_id)
			VALUES ($1, 'file', $2, $3)`, folder, root+"/S01E02.mkv", tvdb); err != nil {
			t.Fatal(err)
		}
	}
	queue := NewSeriesRootMatchQueueRepository(pool)
	if err := queue.SyncInScope(ctx, folder, root); err != nil {
		t.Fatal(err)
	}
	if _, err := queue.FlushQuietWindow(ctx, folder, root); err != nil {
		t.Fatal(err)
	}
	files := scanner.NewFileRepository(pool)
	service := NewMetadataService(NewChainRepository(pool), nil, nil,
		catalog.NewItemRepository(pool), catalog.NewProviderIDRepository(pool),
		catalog.NewEpisodeRepository(pool), catalog.NewSeasonRepository(pool),
		catalog.NewLibraryItemRepository(pool), catalog.NewFolderRepository(pool),
		nil, files, NewSkippedRootRepository(pool), nil, catalog.NewRootClaimRepository(pool))
	service.hooks.createOrFindSkeleton = func(context.Context, *models.MediaFile, int) (*skeletonResult, error) {
		return &skeletonResult{ContentID: first, ItemStatus: "unmatched"}, nil
	}
	service.hooks.process = func(_ context.Context, req ProcessRequest) (*ProcessResult, error) {
		return &ProcessResult{ContentID: req.ContentID, Decision: &MatchDecision{Outcome: MatchOutcomeCandidateRejected}}, nil
	}
	worker := NewMatchWorker(service, files, 1, 1, 0)
	worker.SetSeriesRootClaimer(queue, true)

	if parked {
		checkParkedSplit(t, worker, queue, folder, root, other, tvdb)
		return
	}
	// A temporary link failure must leave the root retryable even when
	// the provider rejected the oldest file.
	linkErr := errors.New("episode link failed")
	service.hooks.ensureSeriesEpisodeLinks = func(context.Context, string) error { return linkErr }
	if _, err := worker.ProcessAllByFolderAndPathPrefix(ctx, folder, root, time.Time{}); !errors.Is(err, linkErr) {
		t.Fatalf("want link failure, got %v", err)
	}
	entries, _, err := queue.ListByFolder(ctx, folder, 10, 0)
	if err != nil || len(entries) != 1 || entries[0].FailureKind != string(MatchOutcomeProviderTransient) ||
		entries[0].DeterministicAttemptCount != 0 || !entries[0].AvailableAt.After(time.Now()) {
		t.Fatalf("want transient retry, got %+v, %v", entries, err)
	}
	service.hooks.ensureSeriesEpisodeLinks = nil
	if _, err := pool.Exec(ctx, "UPDATE series_root_match_queue SET available_at = now() WHERE media_folder_id = $1", folder); err != nil {
		t.Fatal(err)
	}
	if _, err := worker.ProcessAllByFolderAndPathPrefix(ctx, folder, root, time.Time{}); err != nil {
		t.Fatal(err)
	}
	entries, _, err = queue.ListByFolder(ctx, folder, 10, 0)
	if err != nil || len(entries) != 1 || entries[0].FailureKind != string(MatchOutcomeCandidateRejected) ||
		entries[0].DeterministicAttemptCount != 1 || !entries[0].AvailableAt.After(time.Now()) {
		t.Fatalf("want rejection with backoff, got %+v, %v", entries, err)
	}
	var linked bool
	if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM media_files
		WHERE media_folder_id = $1 AND content_id = $2 AND episode_id = $3)`,
		folder, other, "episode-tvdb-"+tvdb+"-1-2").Scan(&linked); err != nil || !linked {
		t.Fatalf("matched sibling was not repaired: %v", err)
	}
}

func checkParkedSplit(t *testing.T, worker *MatchWorker, queue *SeriesRootMatchQueueRepository, folder int, root, other, tvdb string) {
	t.Helper()
	ctx := t.Context()
	if _, err := queue.pool.Exec(ctx, `UPDATE series_root_match_queue SET state='parked', parked_at=NOW(),
				deterministic_attempt_count=3, failure_kind='candidate_rejected', available_at=NOW()+interval '1 day'
				WHERE media_folder_id=$1`, folder); err != nil {
		t.Fatal(err)
	}
	// Startup and the next scan can both discover the same repair.
	for range 2 {
		if err := queue.SyncForFolder(ctx, folder); err != nil {
			t.Fatal(err)
		}
	}
	worker.service.hooks.process = func(context.Context, ProcessRequest) (*ProcessResult, error) {
		t.Error("parked identity was retried")
		return nil, nil
	}
	checkParkedRepairFailure(t, worker, queue, folder, root, other)
	if _, err := worker.ProcessAllByFolderAndPathPrefix(ctx, folder, root, time.Time{}); err != nil {
		t.Fatal(err)
	}
	var repaired bool
	if err := queue.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM media_files mf
				JOIN series_root_match_queue q USING (media_folder_id, observed_root_path)
				WHERE mf.media_folder_id = $1 AND mf.content_id = $2 AND mf.episode_id = $3
				AND q.state='parked' AND q.deterministic_attempt_count=3 AND q.failure_kind='candidate_rejected')`,
		folder, other, "episode-tvdb-"+tvdb+"-1-2").Scan(&repaired); err != nil || !repaired {
		t.Fatalf("want repaired sibling and unchanged parked identity: %v", err)
	}

	seedSeriesRootScopeFiles(t, queue.pool, folder, []seriesRootScopeFile{{root, "S01E03.mkv"}})
	if err := queue.SyncInScope(ctx, folder, root); err != nil {
		t.Fatal(err)
	}
	checkRootDelay(t, queue.pool, folder, seriesRootQueueQuietWindow)
}

// A parked identity's link repair must not cancel the next root in the scan.
func checkParkedRepairFailure(t *testing.T, worker *MatchWorker, queue *SeriesRootMatchQueueRepository, folder int, root, other string) {
	t.Helper()
	ctx := t.Context()
	pool := queue.pool
	healthy, id, _ := insertRenumberTestSeries(t, pool, 760_000_000, "Healthy")
	episode := seedEpisodeRows(t, newIdentifyLockFixture(pool), healthy, id)[0]
	if _, err := pool.Exec(ctx, `INSERT INTO media_files (media_folder_id,file_path,observed_root_path,file_size,content_id,season_number,episode_number)
		VALUES ($1,$2||'/S01E01.mkv',$2,1024,$3,1,1)`, folder, root+"-healthy", healthy); err != nil {
		t.Fatal(err)
	}
	if err := queue.SyncForFolder(ctx, folder); err != nil {
		t.Fatal(err)
	}
	jobs, err := queue.ClaimByFolderAndPathPrefix(ctx, folder, "/tv", 2, time.Time{})
	if err != nil || len(jobs) != 2 {
		t.Fatalf("claim two roots: %v, %v", jobs, err)
	}
	if !jobs[0].RepairOnly {
		slices.Reverse(jobs)
	}
	worker.service.hooks.ensureSeriesEpisodeLinks = func(ctx context.Context, series string) error {
		if series == other {
			return errors.New("temporary link failure")
		}
		_, err := scanner.NewFileRepository(pool).BulkLinkEpisodesBySeries(ctx, series)
		return err
	}
	_, err = worker.processSeriesRoots(ctx, jobs)
	worker.service.hooks.ensureSeriesEpisodeLinks = nil
	if err != nil {
		t.Errorf("parked repair failed the batch: %v", err)
	}
	var linked bool
	if err := pool.QueryRow(ctx, `SELECT episode_id IS NOT DISTINCT FROM $2 FROM media_files WHERE content_id=$1`, healthy, episode).Scan(&linked); err != nil || !linked {
		t.Errorf("healthy root left unlinked: %v", err)
	}
	tag, err := pool.Exec(ctx, `UPDATE series_root_match_queue SET available_at=now()
		WHERE media_folder_id=$1 AND observed_root_path=$2 AND state='pending' AND parked_at IS NOT NULL
		AND failure_kind='candidate_rejected' AND deterministic_attempt_count=3 AND lease_token='' AND available_at>now()`, folder, root)
	if err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("parked repair did not retain identity and back off: %v", err)
	}
}
