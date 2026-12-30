package metadata

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Silo-Server/silo-server/internal/models"
)

type fakeWorkerFolderRepo struct {
	folders map[int]*models.MediaFolder
}

func (r *fakeWorkerFolderRepo) GetByID(_ context.Context, id int) (*models.MediaFolder, error) {
	if folder, ok := r.folders[id]; ok {
		cp := *folder
		return &cp, nil
	}
	return nil, fmt.Errorf("folder not found: %d", id)
}

func (r *fakeWorkerFolderRepo) ListByIDs(_ context.Context, ids []int) ([]*models.MediaFolder, error) {
	var out []*models.MediaFolder
	for _, id := range ids {
		if folder, ok := r.folders[id]; ok && folder.Enabled {
			cp := *folder
			out = append(out, &cp)
		}
	}
	return out, nil
}

type fakeSeriesQueueRepo struct {
	jobs             []models.SeriesRootMatchJob
	errors           map[string]string
	deleted          map[string]struct{}
	lastAttemptedAt  map[string]time.Time
	claimCalls       int
	scopedClaimCalls int
	claimErr         error
	releasedLeases   []string
}

func newFakeSeriesQueueRepo(jobs ...models.SeriesRootMatchJob) *fakeSeriesQueueRepo {
	return &fakeSeriesQueueRepo{
		jobs:            append([]models.SeriesRootMatchJob(nil), jobs...),
		errors:          make(map[string]string),
		deleted:         make(map[string]struct{}),
		lastAttemptedAt: make(map[string]time.Time),
	}
}

func (r *fakeSeriesQueueRepo) Claim(_ context.Context, limit int) ([]models.SeriesRootMatchJob, error) {
	r.claimCalls++
	if r.claimErr != nil {
		return nil, r.claimErr
	}
	return r.claim(limit, time.Time{})
}

func (r *fakeSeriesQueueRepo) ClaimByFolderAndPathPrefix(_ context.Context, folderID int, pathPrefix string, limit int, attemptBefore time.Time) ([]models.SeriesRootMatchJob, error) {
	r.scopedClaimCalls++
	out := make([]models.SeriesRootMatchJob, 0, len(r.jobs))
	for _, job := range r.jobs {
		if job.MediaFolderID != folderID {
			continue
		}
		if pathPrefix != "" && job.SampleFilePath != pathPrefix && !strings.HasPrefix(job.SampleFilePath, pathPrefix+"/") &&
			job.ObservedRootPath != pathPrefix && !strings.HasPrefix(job.ObservedRootPath, pathPrefix+"/") {
			continue
		}
		key := fmt.Sprintf("%d:%s", job.MediaFolderID, job.ObservedRootPath)
		if claimedAt := r.lastAttemptedAt[key]; !attemptBefore.IsZero() && !claimedAt.IsZero() && !claimedAt.Before(attemptBefore) {
			continue
		}
		job.LeaseToken = "fake-series-lease"
		out = append(out, job)
		r.lastAttemptedAt[key] = time.Now().UTC()
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out, nil
}

func (r *fakeSeriesQueueRepo) claim(limit int, _ time.Time) ([]models.SeriesRootMatchJob, error) {
	if limit <= 0 || limit > len(r.jobs) {
		limit = len(r.jobs)
	}
	out := append([]models.SeriesRootMatchJob(nil), r.jobs[:limit]...)
	for i, job := range out {
		out[i].LeaseToken = "fake-series-lease"
		key := fmt.Sprintf("%d:%s", job.MediaFolderID, job.ObservedRootPath)
		r.lastAttemptedAt[key] = time.Now().UTC()
	}
	return out, nil
}

func (r *fakeSeriesQueueRepo) Delete(_ context.Context, folderID int, observedRootPath, _ string) error {
	r.deleted[fmt.Sprintf("%d:%s", folderID, observedRootPath)] = struct{}{}
	filtered := r.jobs[:0]
	for _, job := range r.jobs {
		if job.MediaFolderID == folderID && job.ObservedRootPath == observedRootPath {
			continue
		}
		filtered = append(filtered, job)
	}
	r.jobs = filtered
	return nil
}

func (r *fakeSeriesQueueRepo) UpdateError(_ context.Context, folderID int, observedRootPath, _ string, errText string) error {
	r.errors[fmt.Sprintf("%d:%s", folderID, observedRootPath)] = errText
	return nil
}

func (r *fakeSeriesQueueRepo) UpdateFailure(ctx context.Context, folderID int, observedRootPath, leaseToken string, failure MatchFailure) error {
	return r.UpdateError(ctx, folderID, observedRootPath, leaseToken, failure.Message)
}

func (r *fakeSeriesQueueRepo) ReleaseLease(_ context.Context, leaseToken string) (int, error) {
	r.releasedLeases = append(r.releasedLeases, leaseToken)
	return 1, nil
}

type fakeMovieQueueRepo struct {
	files            []*models.MediaFile
	errors           map[int]string
	deleted          map[int]struct{}
	lastAttemptedAt  map[int]time.Time
	claimCalls       int
	scopedClaimCalls int
	claimErr         error
	releasedLeases   []string
}

func newFakeMovieQueueRepo(files ...*models.MediaFile) *fakeMovieQueueRepo {
	cp := make([]*models.MediaFile, 0, len(files))
	for _, file := range files {
		if file == nil {
			continue
		}
		fileCopy := *file
		cp = append(cp, &fileCopy)
	}
	return &fakeMovieQueueRepo{
		files:           cp,
		errors:          make(map[int]string),
		deleted:         make(map[int]struct{}),
		lastAttemptedAt: make(map[int]time.Time),
	}
}

func (r *fakeMovieQueueRepo) Claim(_ context.Context, limit int) ([]models.MovieMatchJob, error) {
	r.claimCalls++
	if r.claimErr != nil {
		return nil, r.claimErr
	}
	return r.claim(limit, 0, "", time.Time{})
}

func (r *fakeMovieQueueRepo) ClaimByFolderAndPathPrefix(_ context.Context, folderID int, pathPrefix string, limit int, attemptBefore time.Time) ([]models.MovieMatchJob, error) {
	r.scopedClaimCalls++
	return r.claim(limit, folderID, pathPrefix, attemptBefore)
}

func (r *fakeMovieQueueRepo) claim(limit int, folderID int, pathPrefix string, attemptBefore time.Time) ([]models.MovieMatchJob, error) {
	out := make([]models.MovieMatchJob, 0, len(r.files))
	for _, file := range r.files {
		if file == nil {
			continue
		}
		if folderID > 0 && file.MediaFolderID != folderID {
			continue
		}
		if pathPrefix != "" && file.FilePath != pathPrefix && !strings.HasPrefix(file.FilePath, pathPrefix+"/") {
			continue
		}
		if claimedAt := r.lastAttemptedAt[file.ID]; !attemptBefore.IsZero() && !claimedAt.IsZero() && !claimedAt.Before(attemptBefore) {
			continue
		}
		fileCopy := *file
		out = append(out, models.MovieMatchJob{File: &fileCopy, LeaseToken: "fake-movie-lease"})
		r.lastAttemptedAt[file.ID] = time.Now().UTC()
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out, nil
}

func (r *fakeMovieQueueRepo) Discard(ctx context.Context, id int, token string) error {
	return r.Delete(ctx, id, token)
}

func (r *fakeMovieQueueRepo) Delete(_ context.Context, mediaFileID int, _ string) error {
	r.deleted[mediaFileID] = struct{}{}
	filtered := r.files[:0]
	for _, file := range r.files {
		if file != nil && file.ID == mediaFileID {
			continue
		}
		filtered = append(filtered, file)
	}
	r.files = filtered
	return nil
}

func (r *fakeMovieQueueRepo) UpdateError(_ context.Context, mediaFileID int, _ string, errText string) error {
	r.errors[mediaFileID] = errText
	return nil
}

func (r *fakeMovieQueueRepo) UpdateFailure(ctx context.Context, mediaFileID int, leaseToken string, failure MatchFailure) error {
	return r.UpdateError(ctx, mediaFileID, leaseToken, failure.Message)
}

func (r *fakeMovieQueueRepo) ReleaseLease(_ context.Context, leaseToken string) (int, error) {
	r.releasedLeases = append(r.releasedLeases, leaseToken)
	return 1, nil
}

func TestDrainMovies_ReleasesUnfinishedBatchOnCancellation(t *testing.T) {
	const leaseToken = "movie-batch"
	repo := newFakeMovieQueueRepo()
	worker := NewMatchWorker(nil, nil, 2, 10, 0)
	worker.movieClaimer = repo
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	_, processed, _ := worker.drainMovies(ctx, 1, 10, func(context.Context, int) ([]models.MovieMatchJob, error) {
		cancel() // the scan ends as its claim returns
		return []models.MovieMatchJob{
			{File: &models.MediaFile{ID: 1}, LeaseToken: leaseToken},
			{File: &models.MediaFile{ID: 2}, LeaseToken: leaseToken},
		}, nil
	})

	if processed != 0 {
		t.Fatalf("processed = %d, want 0", processed)
	}
	if got := repo.releasedLeases; len(got) != 1 || got[0] != leaseToken {
		t.Fatalf("released leases = %v, want [%s]", got, leaseToken)
	}
}

// timedMovieQueue hands out films that take a given time to match, and counts
// the films under a lease.
type timedMovieQueue struct {
	MovieFileClaimer
	mu     sync.Mutex
	takes  []time.Duration // by file ID, starting at 1
	next   int
	leases map[string]int // unfinished films by lease token
	peak   int
	claims int
	// releases counts how often a whole lease was given up.
	releases int
}

func (q *timedMovieQueue) Claim(ctx context.Context, limit int) ([]models.MovieMatchJob, error) {
	return q.ClaimByFolderAndPathPrefix(ctx, 10, "", limit, time.Time{})
}

func (q *timedMovieQueue) ClaimByFolderAndPathPrefix(_ context.Context, folderID int, _ string, limit int, _ time.Time) ([]models.MovieMatchJob, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.claims++
	token := fmt.Sprintf("lease-%d", q.next)
	var jobs []models.MovieMatchJob
	for len(jobs) < limit && q.next < len(q.takes) {
		q.next++
		jobs = append(jobs, models.MovieMatchJob{LeaseToken: token, File: &models.MediaFile{
			ID: q.next, MediaFolderID: folderID, FilePath: fmt.Sprintf("/media/movies/Title %d/Title %d.mkv", q.next, q.next),
		}})
	}
	leased := len(jobs)
	for _, n := range q.leases {
		leased += n
	}
	if len(jobs) > 0 {
		q.leases[token] = len(jobs)
	}
	q.peak = max(q.peak, leased)
	return jobs, nil
}

func (q *timedMovieQueue) Delete(_ context.Context, _ int, token string) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.leases[token]--
	return nil
}

func (q *timedMovieQueue) ReleaseLease(_ context.Context, token string) (int, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	delete(q.leases, token)
	q.releases++
	return 0, nil
}

// timedMovieWorker returns a worker that takes queue's times to match its films.
func timedMovieWorker(queue *timedMovieQueue, workers int) *MatchWorker {
	h := newTestHarness()
	setWorkerFolder(h, "movies")
	h.service.hooks.createOrFindSkeleton = func(_ context.Context, file *models.MediaFile, _ int) (*skeletonResult, error) {
		return &skeletonResult{ContentID: strconv.Itoa(file.ID), IsNew: true, Type: "movie", Title: "Title", ItemStatus: "pending"}, nil
	}
	h.service.hooks.process = func(_ context.Context, req ProcessRequest) (*ProcessResult, error) {
		id, err := strconv.Atoi(req.ContentID)
		if err != nil {
			return nil, err
		}
		time.Sleep(queue.takes[id-1]) //nolint:forbidigo // synctest's fake clock
		return &ProcessResult{Updated: true}, nil
	}
	worker := NewMatchWorker(h.service, h.fileRepo, workers, 500, 0)
	worker.SetMovieFileClaimer(queue)
	return worker
}

// A title can take many times as long as the next one. It must hold up one
// worker and not the rest of the library. A scan leases no more titles than it
// has workers: those of a killed server stay leased for hours.
func TestMatchWorkerDoesNotWaitForTheSlowestTitle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		queue := &timedMovieQueue{leases: map[string]int{}, takes: []time.Duration{
			10 * time.Second, 3 * time.Second, 3 * time.Second, 2 * time.Second, time.Second, time.Second,
		}}
		worker := timedMovieWorker(queue, 2)

		start := time.Now()
		processed, err := worker.ProcessAllByFolderAndPathPrefix(t.Context(), 10, "/media/movies", time.Time{})
		if err != nil || processed != len(queue.takes) {
			t.Fatalf("processed %d of %d titles, error %v", processed, len(queue.takes), err)
		}
		if took := time.Since(start); took != 10*time.Second {
			t.Errorf("matching took %v, want 10s: the time of the slowest title", took)
		}
		if queue.peak > 2 {
			t.Errorf("leased up to %d titles for 2 workers", queue.peak)
		}
		// Each reads the whole queue, once per title it would be all of it squared.
		if queue.releases > 0 {
			t.Errorf("gave up the leases of matched titles %d times", queue.releases)
		}
	})
}

// Each claim of the match task reads past every due title of a disabled
// library. Claiming one title at a time read eight times as much.
func TestMatchTaskClaimsInBatches(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const workers = 4
		queue := &timedMovieQueue{leases: map[string]int{}, takes: slices.Repeat([]time.Duration{time.Second, 2 * time.Second}, 10)}
		processed, err := timedMovieWorker(queue, workers).ProcessBatch(t.Context())
		if err != nil || processed != len(queue.takes) {
			t.Fatalf("processed %d of %d titles, error %v", processed, len(queue.takes), err)
		}
		// One more finds the queue empty.
		if most := len(queue.takes)/workers + 1; queue.claims > most {
			t.Errorf("claimed %d times for %d titles, want at most %d", queue.claims, len(queue.takes), most)
		}
	})
}

// A drain that a failure or a cancel cuts short tells the caller why and leaves
// nothing leased, whether or not a worker had started the title. What it kept
// would wait for hours.
func TestDrainMatchJobsLeavesNothingLeased(t *testing.T) {
	const workers = 3
	broken := errors.New("queue is gone")
	for name, tc := range map[string]struct {
		claim func(claims int, cancelScan func()) error
		match func(job int, cancelScan func()) error
		want  error
	}{
		"a title fails": {match: func(job int, _ func()) error {
			if job == 2 {
				return broken
			}
			return nil
		}, want: broken},
		"a later claim fails": {claim: func(claims int, _ func()) error {
			if claims == 2 {
				return broken
			}
			return nil
		}, want: broken},
		"the scan is canceled while matching": {match: func(job int, cancelScan func()) error {
			if job == 4 {
				cancelScan()
			}
			return nil
		}, want: context.Canceled},
		"the scan is canceled while claiming": {claim: func(_ int, cancelScan func()) error {
			cancelScan()
			return nil
		}, want: context.Canceled},
	} {
		for _, refill := range []int{1, workers} {
			t.Run(fmt.Sprintf("%s, refill %d", name, refill), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					scan, cancelScan := context.WithCancel(t.Context())
					defer cancelScan()
					var mu sync.Mutex
					leased, claims, jobs := map[int]bool{}, 0, 0
					claimed, _, err := drainMatchJobs(scan, workers, refill, 100, func(_ context.Context, limit int) ([]int, error) {
						mu.Lock()
						defer mu.Unlock()
						claims++
						if tc.claim != nil {
							if err := tc.claim(claims, cancelScan); err != nil {
								return nil, err
							}
						}
						var batch []int
						for range limit {
							jobs++
							batch, leased[jobs] = append(batch, jobs), true
						}
						return batch, nil
					}, func(batch []int) {
						mu.Lock()
						defer mu.Unlock()
						for _, job := range batch {
							delete(leased, job)
						}
					}, func(ctx context.Context, job int, _ *sync.Map) (int, error) {
						if tc.match != nil {
							if err := tc.match(job, cancelScan); err != nil {
								return 0, err
							}
						}
						select {
						case <-ctx.Done():
							return 0, nil
						case <-time.After(time.Duration(job) * time.Second):
							mu.Lock()
							defer mu.Unlock()
							delete(leased, job)
							return 1, nil
						}
					})
					if !errors.Is(err, tc.want) {
						t.Errorf("error %v, want %v", err, tc.want)
					}
					if claimed == 100 || len(leased) > 0 {
						t.Errorf("claimed %d jobs and kept %v", claimed, leased)
					}
				})
			})
		}
	}
}

func TestWorkerProcessAllByFolderAndPathPrefix_MovieQueueFailureDoesNotStopLaterClaims(t *testing.T) {
	h := newTestHarness()
	ctx := context.Background()
	setWorkerFolder(h, "movies")

	first := &models.MediaFile{
		ID:            1,
		MediaFolderID: 10,
		FilePath:      "/media/movies/Inception (2010)/Inception.mkv",
	}
	second := &models.MediaFile{
		ID:            2,
		MediaFolderID: 10,
		FilePath:      "/media/movies/Interstellar (2014)/Interstellar.mkv",
	}
	movieQueueRepo := newFakeMovieQueueRepo(first, second)

	processCalls := 0
	h.service.hooks.process = func(_ context.Context, req ProcessRequest) (*ProcessResult, error) {
		processCalls++
		if req.ContentID == h.fileRepo.contentIDs[first.ID] {
			return nil, ErrMetadataNotFound
		}
		return &ProcessResult{Updated: true}, nil
	}

	worker := NewMatchWorker(h.service, h.fileRepo, 1, 1, 0)
	worker.SetMovieFileClaimer(movieQueueRepo)
	processed, err := worker.ProcessAllByFolderAndPathPrefix(ctx, 10, "/media/movies", time.Time{})
	if err != nil {
		t.Fatalf("ProcessAllByFolderAndPathPrefix error = %v", err)
	}

	if processed != 1 {
		t.Fatalf("processed = %d, want 1 successful item", processed)
	}
	if processCalls != 2 {
		t.Fatalf("processCalls = %d, want 2", processCalls)
	}
	if _, ok := movieQueueRepo.deleted[first.ID]; ok {
		t.Fatal("did not expect failed movie queue row to be deleted")
	}
	if _, ok := movieQueueRepo.deleted[second.ID]; !ok {
		t.Fatal("expected successful movie queue row to be deleted")
	}
	if movieQueueRepo.errors[first.ID] == "" {
		t.Fatal("expected failed movie queue row to record an error")
	}
}

func TestSeriesRootRetryFailurePreservesMatchedItem(t *testing.T) {
	for _, providerError := range []bool{false, true} {
		t.Run(fmt.Sprint(providerError), func(t *testing.T) {
			h := newTestHarness()
			ctx := t.Context()
			const contentID = "series-existing-match"
			const root = "/shows/Example Show"
			setWorkerFolder(h, "series")
			if err := h.itemRepo.Upsert(ctx, &models.MediaItem{ContentID: contentID, Status: "matched", Title: "Example Show", Type: "series", TvdbID: "123"}); err != nil {
				t.Fatal(err)
			}
			file := &models.MediaFile{ID: 1, MediaFolderID: 10, FilePath: root + "/Season 01/Example.Show.S01E01.mkv", ObservedRootPath: root, GroupKeyVersion: 1, ContentGroupKey: "v1|series|example_show|0", ContentID: contentID, BaseTitle: "Example Show", BaseType: "series"}
			h.fileRepo.setGroupFiles(10, 1, file.ContentGroupKey, file)
			h.fileRepo.contentIDs[file.ID] = contentID
			called := false
			h.service.hooks.process = func(context.Context, ProcessRequest) (*ProcessResult, error) {
				called = true
				if providerError {
					return nil, ErrMetadataNotFound
				}
				return &ProcessResult{Updated: false}, nil
			}
			job := models.SeriesRootMatchJob{MediaFolderID: 10, ObservedRootPath: root, SampleFilePath: file.FilePath, ObservedFileCount: 1, RerunRequested: true}
			queue := newFakeSeriesQueueRepo(job)
			worker := NewMatchWorker(h.service, h.fileRepo, 1, 10, 0)
			worker.SetSeriesRootClaimer(queue, true)
			if _, err := worker.processSeriesRoot(ctx, job, nil); err != nil {
				t.Fatal(err)
			}
			if !called {
				t.Fatal("expected provider retry")
			}
			item, err := h.itemRepo.GetByID(ctx, contentID)
			if err != nil {
				t.Fatal(err)
			}
			if item.Status != "matched" || item.TvdbID != "123" {
				t.Fatalf("retry discarded existing match: status=%s provider=%s", item.Status, item.TvdbID)
			}
			if _, deleted := queue.deleted["10:"+root]; deleted {
				t.Fatal("failed retry must retain its queue entry")
			}
		})
	}
}

// setWorkerFolder registers folder 10 as an enabled library of folderType.
func setWorkerFolder(h *testHarness, folderType string) {
	h.service.folderRepo = &fakeWorkerFolderRepo{
		folders: map[int]*models.MediaFolder{10: {ID: 10, Type: folderType, Enabled: true}},
	}
}
