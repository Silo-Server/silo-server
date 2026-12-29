package metadata

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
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

func (r *fakeSeriesQueueRepo) ClaimsByFolderAndPathPrefix(_ context.Context, folderID int, pathPrefix string, attemptBefore time.Time) matchQueueClaim[models.SeriesRootMatchJob] {
	return func(_ context.Context, limit int) ([]models.SeriesRootMatchJob, error) {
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

func (r *fakeSeriesQueueRepo) Release(_ context.Context, _ int, _, leaseToken string) (int, error) {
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

func (r *fakeMovieQueueRepo) ClaimsByFolderAndPathPrefix(_ context.Context, folderID int, pathPrefix string, attemptBefore time.Time) matchQueueClaim[models.MovieMatchJob] {
	return func(_ context.Context, limit int) ([]models.MovieMatchJob, error) {
		r.scopedClaimCalls++
		return r.claim(limit, folderID, pathPrefix, attemptBefore)
	}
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

func (r *fakeMovieQueueRepo) Release(_ context.Context, _ int, leaseToken string) (int, error) {
	r.releasedLeases = append(r.releasedLeases, leaseToken)
	return 1, nil
}

// timedMovieQueue hands out movies that take a given time to match, and checks
// that a job is still leased when it is settled.
type timedMovieQueue struct {
	MovieFileClaimer
	mu       sync.Mutex
	takes    []time.Duration // by file ID, starting at 1
	next     int
	leases   map[string][]int // unfinished file IDs by lease token
	peak     int
	settled  int
	unleased int
}

func (q *timedMovieQueue) ClaimsByFolderAndPathPrefix(_ context.Context, folderID int, _ string, _ time.Time) matchQueueClaim[models.MovieMatchJob] {
	return func(_ context.Context, limit int) ([]models.MovieMatchJob, error) {
		q.mu.Lock()
		defer q.mu.Unlock()
		token := fmt.Sprintf("lease-%d", q.next)
		var jobs []models.MovieMatchJob
		for len(jobs) < limit && q.next < len(q.takes) {
			q.next++
			file := &models.MediaFile{ID: q.next, MediaFolderID: folderID, FilePath: fmt.Sprintf("/media/movies/Title %d/Title %d.mkv", q.next, q.next)}
			jobs = append(jobs, models.MovieMatchJob{File: file, LeaseToken: token})
			q.leases[token] = append(q.leases[token], file.ID)
		}
		leased := 0
		for _, ids := range q.leases {
			leased += len(ids)
		}
		q.peak = max(q.peak, leased)
		return jobs, nil
	}
}

func (q *timedMovieQueue) Delete(_ context.Context, id int, token string) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.settled++
	at := slices.Index(q.leases[token], id)
	if at < 0 {
		q.unleased++
		return nil
	}
	q.leases[token] = slices.Delete(q.leases[token], at, at+1)
	return nil
}

func (q *timedMovieQueue) UpdateError(ctx context.Context, id int, token, _ string) error {
	return q.Delete(ctx, id, token)
}

func (q *timedMovieQueue) Release(_ context.Context, _ int, token string) (int, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	delete(q.leases, token)
	return 0, nil
}

// A title can take many times as long as the next one. It must hold up one
// worker, not the rest of the library, and never lose or outgrow its lease.
func TestMatchWorkerDoesNotWaitForTheSlowestTitle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		queue := &timedMovieQueue{leases: map[string][]int{}, takes: []time.Duration{
			10 * time.Second, 3 * time.Second, 3 * time.Second, 2 * time.Second, time.Second, time.Second,
		}}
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
		worker := NewMatchWorker(h.service, h.fileRepo, 2, 500, 0)
		worker.SetMovieFileClaimer(queue)

		start := time.Now()
		processed, err := worker.ProcessAllByFolderAndPathPrefix(t.Context(), 10, "/media/movies", time.Time{})
		if err != nil || processed != len(queue.takes) {
			t.Fatalf("processed %d of %d titles, error %v", processed, len(queue.takes), err)
		}
		if took := time.Since(start); took != 10*time.Second {
			t.Errorf("matching took %v, want 10s: the time of the slowest title", took)
		}
		if queue.peak > 2 || queue.unleased > 0 {
			t.Errorf("leased up to %d titles for 2 workers, %d settled without their lease", queue.peak, queue.unleased)
		}
	})
}

type unmatchableMixedFiles struct {
	UnmatchedFileLister
	MixedFileClaimer
}

func (unmatchableMixedFiles) ClaimUnmatchedMixed(context.Context, int) ([]*models.MediaFile, error) {
	return []*models.MediaFile{{ID: 1, MediaFolderID: 10, FilePath: "/media/mixed/Unknown/Unknown.mkv"}}, nil
}

// The match task repeats a batch at once when it is told to. A file outside
// the queues has no backoff, so repeating it would search the providers for
// the same title until the task's time limit.
func TestMatchBatchAsksForMoreOnlyFromAQueueNoScanDrains(t *testing.T) {
	h := newTestHarness()
	setWorkerFolder(h, "movies")
	h.service.hooks.process = func(context.Context, ProcessRequest) (*ProcessResult, error) {
		return &ProcessResult{Updated: true}, nil
	}
	for name, tc := range map[string]struct {
		queued   []*models.MediaFile
		scanning bool
		want     bool
	}{
		"queue":              {queued: []*models.MediaFile{{ID: 2, MediaFolderID: 10, FilePath: "/media/movies/Heat (1995)/Heat.mkv"}}, want: true},
		"queue, with a scan": {queued: []*models.MediaFile{{ID: 3, MediaFolderID: 10, FilePath: "/media/movies/Ronin (1998)/Ronin.mkv"}}, scanning: true},
		"outside the queues": {},
	} {
		t.Run(name, func(t *testing.T) {
			worker := NewMatchWorker(h.service, unmatchableMixedFiles{}, 1, 10, 0)
			worker.SetSeriesRootClaimer(newFakeSeriesQueueRepo(), true)
			worker.SetMovieFileClaimer(newFakeMovieQueueRepo(tc.queued...))
			if tc.scanning {
				worker.scans.Add(1)
			}
			processed, more, err := worker.ProcessBatch(t.Context())
			if err != nil || processed != 1 {
				t.Fatalf("processed %d files, error %v; want 1", processed, err)
			}
			if more != tc.want {
				t.Errorf("asked for another batch: %t, want %t", more, tc.want)
			}
		})
	}
}

// A drain must end when a job fails, when a claim fails, when the scan is
// canceled, and when a job keeps coming back unfinished. It then leaves nothing
// leased, never leases more than one job a worker, and tells the caller why.
func TestDrainMatchQueueStopsCleanly(t *testing.T) {
	broken := errors.New("queue is gone")
	const workers = 3
	for name, tc := range map[string]struct {
		claimErr func(claims int, cancelScan func()) error
		process  func(ctx context.Context, job int, cancelScan func()) (int, error)
		want     error
		maxJobs  int
		handBack bool
	}{
		// The others only end when they are canceled, also while a worker is
		// still claiming.
		"a job fails": {
			process: func(ctx context.Context, job int, _ func()) (int, error) {
				if job == 1 {
					time.Sleep(time.Second) //nolint:forbidigo // synctest's fake clock
					return 0, broken
				}
				<-ctx.Done()
				return 0, nil
			},
			want: broken, maxJobs: workers,
		},
		"a claim fails": {
			claimErr: func(claims int, _ func()) error {
				if claims == workers {
					return broken
				}
				return nil
			},
			process: func(ctx context.Context, _ int, _ func()) (int, error) {
				<-ctx.Done()
				return 0, nil
			},
			want: broken, maxJobs: workers,
		},
		"the scan is canceled": {
			process: func(ctx context.Context, job int, cancelScan func()) (int, error) {
				if job == 1 {
					time.Sleep(time.Second) //nolint:forbidigo // synctest's fake clock
					cancelScan()
					return 1, nil
				}
				<-ctx.Done()
				return 0, nil
			},
			want: context.Canceled, maxJobs: workers,
		},
		"the scan is canceled during a claim": {
			claimErr: func(_ int, cancelScan func()) error {
				cancelScan()
				return nil
			},
			process: func(context.Context, int, func()) (int, error) {
				return 0, errors.New("matched a title for a canceled scan")
			},
			want: context.Canceled, maxJobs: 1,
		},
		// Handing a job back makes it due at once. Retrying it until the limit
		// would hammer the database and the providers.
		"every job comes back unfinished": {
			process: func(context.Context, int, func()) (int, error) { return 0, nil },
			maxJobs: 2*workers - 1, handBack: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				scan, cancelScan := context.WithCancel(t.Context())
				defer cancelScan()
				var mu sync.Mutex
				leased, peak, claims := map[int]bool{}, 0, 0
				count := func(n int) func() int { return func() int { return n } }
				done, err := drainMatchQueue(scan, count(workers), count(100), matchQueueJobs[int]{
					claim: func(_ context.Context, limit int) ([]int, error) {
						mu.Lock()
						defer mu.Unlock()
						claims++
						if tc.claimErr != nil {
							if err := tc.claimErr(claims, cancelScan); err != nil {
								return nil, err
							}
						}
						var jobs []int
						for i := range limit {
							jobs = append(jobs, claims+i)
							leased[claims+i] = true
						}
						peak = max(peak, len(leased))
						return jobs, nil
					},
					process: func(ctx context.Context, job int) (int, error) {
						n, err := tc.process(ctx, job, cancelScan)
						if n > 0 {
							mu.Lock()
							defer mu.Unlock()
							delete(leased, job)
						}
						return n, err
					},
					release: func(_ context.Context, job int) bool {
						mu.Lock()
						defer mu.Unlock()
						had := leased[job]
						delete(leased, job)
						return had
					},
				})
				if !errors.Is(err, tc.want) || (tc.want == nil && err != nil) {
					t.Errorf("error %v, want %v", err, tc.want)
				}
				if done.claimed > tc.maxJobs || peak > workers || len(leased) > 0 {
					t.Errorf("claimed %d jobs, leased up to %d for %d workers, %d still leased", done.claimed, peak, workers, len(leased))
				}
				if tc.handBack && done.handedBack == 0 {
					t.Error("the caller does not learn that jobs came back unfinished")
				}
			})
		})
	}
}

// An administrator can lower the worker count during a drain. Workers that end
// together must not all stop, or the rest of the library waits for the task.
func TestDrainMatchQueueKeepsWorkersWhenTheirNumberDrops(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var workers, running, peak, next atomic.Int64
		workers.Store(8)
		const jobs = 100
		done, err := drainMatchQueue(t.Context(), func() int { return int(workers.Load()) }, func() int { return 1000 }, matchQueueJobs[int64]{
			claim: func(context.Context, int) ([]int64, error) {
				if job := next.Add(1); job <= jobs {
					return []int64{job}, nil
				}
				return nil, nil
			},
			process: func(_ context.Context, job int64) (int, error) {
				defer running.Add(-1)
				if now := running.Add(1); job > 20 {
					peak.Store(max(peak.Load(), now))
				}
				time.Sleep(time.Second) //nolint:forbidigo // synctest's fake clock
				if job == 8 {
					workers.Store(2)
				}
				return 1, nil
			},
			release: func(context.Context, int64) bool { return false },
		})
		if err != nil || done.processed != jobs {
			t.Errorf("matched %d of %d titles, error %v", done.processed, jobs, err)
		}
		if peak.Load() > 2 {
			t.Errorf("%d titles at once with two workers", peak.Load())
		}
	})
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
