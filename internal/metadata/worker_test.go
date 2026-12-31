package metadata

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"testing"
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

func TestProcessQueuedMovieFiles_ReleasesUnfinishedBatchOnCancellation(t *testing.T) {
	const leaseToken = "movie-batch"
	repo := newFakeMovieQueueRepo()
	worker := NewMatchWorker(nil, nil, 2, 10, 0)
	worker.movieClaimer = repo
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	processed := worker.processQueuedMovieFiles(ctx, []models.MovieMatchJob{
		{File: &models.MediaFile{ID: 1}, LeaseToken: leaseToken},
		{File: &models.MediaFile{ID: 2}, LeaseToken: leaseToken},
	})

	if processed != 0 {
		t.Fatalf("processed = %d, want 0", processed)
	}
	if got := repo.releasedLeases; len(got) != 1 || got[0] != leaseToken {
		t.Fatalf("released leases = %v, want [%s]", got, leaseToken)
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

// A title ending in a bare year is searched whole first. The source tells the
// matcher whether another name confirmed that the year isn't part of the title.
func TestQueuedMatchIdentityAlternatesSplitBareYear(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, title, path string
		want              []MatchIdentityHint
	}{
		{
			name:  "season folder leaves the year out",
			title: "Undercover 2011",
			path:  "/tv/Undercover 2011/Undercover.S01.German.720p.BluRay.x264-THEORY/Undercover.S01E01.mkv",
			want:  []MatchIdentityHint{{Title: "Undercover", Year: 2011, Source: "show_folder"}, {Title: "Undercover", Source: "show_folder"}},
		},
		{
			name:  "file name leaves the year out",
			title: "Undercover 2011",
			path:  "/tv/Undercover 2011/S01/Undercover.S01E01.mkv",
			want:  []MatchIdentityHint{{Title: "Undercover", Year: 2011, Source: "show_folder"}, {Title: "Undercover", Source: "show_folder"}},
		},
		{
			name:  "dated season pack in the library folder",
			title: "Undercover 2011",
			path:  "/tv/Undercover.2011.S01.1080p.BluRay-GRP/Undercover.2011.S01E01.mkv",
			want:  []MatchIdentityHint{{Title: "Undercover", Year: 2011, Source: seriesReleaseYearHintSource}},
		},
		{
			name:  "season folder repeats a number in the title",
			title: "Space 1999",
			path:  "/tv/Space 1999/Space.1999.S01.1080p/Space.1999.S01E01.mkv",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := queuedMatchIdentityAlternates(&models.MediaFile{FilePath: tt.path},
				&skeletonResult{Title: tt.title, Type: matchContentTypeSeries}, "/tv")
			if !slices.Equal(got, tt.want) {
				t.Fatalf("alternates = %+v, want %+v", got, tt.want)
			}
		})
	}
}
