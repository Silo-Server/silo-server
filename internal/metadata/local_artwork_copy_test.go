package metadata

import (
	"context"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/models"
)

// recordingLocalArtworkStore records the lease token of every discovery claim.
type recordingLocalArtworkStore struct {
	tokens []string
}

func (s *recordingLocalArtworkStore) enqueueHeldLocalJobs(_ context.Context, inputs []EnqueueImageCacheJobInput) ([]EnqueueImageCacheJobInput, error) {
	return inputs, nil
}

func (s *recordingLocalArtworkStore) claimQueuedLocalJob(_ context.Context, _ EnqueueImageCacheJobInput, workerID string) (*models.MetadataImageCacheJob, error) {
	s.tokens = append(s.tokens, workerID)
	return nil, nil
}

// Each discovery claim gets its own lease token: when a refresh replaces a
// slot's source while an older copy still runs, the older copy's terminal
// write must not match the newer claim of the same job row.
func TestDiscoveryClaimsUseDistinctLeaseTokens(t *testing.T) {
	store := &recordingLocalArtworkStore{}
	p := newTestImageCacheProcessor(&fakeImageCacheJobs{}, &fakeImageCacher{}, nil, nil, nil)
	in := EnqueueImageCacheJobInput{TargetType: ImageCacheTargetItem, TargetContentID: "movie-1", ImageType: ImageCacheImagePoster, SourcePath: "file:///media/Film/poster.jpg"}
	p.copyDiscoveredLocalArtwork(store, in)
	p.copyDiscoveredLocalArtwork(store, in)
	if len(store.tokens) != 2 || store.tokens[0] == store.tokens[1] {
		t.Fatalf("claim tokens = %q, want two distinct tokens", store.tokens)
	}
}

// Claimed jobs that can no longer start in time to finish inside their lease
// go back to the queue instead of waiting for a worker or the budget, so no
// other server recovers them as abandoned while they wait.
func TestClaimedJobsPastTheirStartDeadlineGoBackToTheQueue(t *testing.T) {
	claimStarted := time.Now()
	if got, want := latestImageCacheJobStart(claimStarted).Sub(claimStarted), ImageCacheLeaseDuration-ImageCacheJobTimeout-imageCacheStoreReserve; got != want {
		t.Fatalf("start window = %s, want %s from the claim's start", got, want)
	}

	root := t.TempDir()
	source := "file://" + writeLocalPoster(t, root)
	var claimed []*models.MetadataImageCacheJob
	for i := int64(1); i <= 3; i++ {
		job := localArtworkJob(source)
		job.ID = i
		claimed = append(claimed, job)
	}
	jobs := &fakeImageCacheJobs{}
	cacher := &fakeByteImageCacher{}
	p := NewImageCacheProcessorWithTargets(jobs, cacher, nil, ImageCacheProcessorTargets{Items: &fakeItemArtworkUpdater{updated: true}})
	p.SetLibraryRootResolver(&fakeLibraryRootResolver{roots: []string{root}})

	// A claim that began a full start window ago: the window ran out while
	// the claim and the page waited.
	stats := p.runClaimedJobs(context.Background(), "w1", claimed, 3,
		time.Now().Add(-(ImageCacheLeaseDuration-ImageCacheJobTimeout-imageCacheStoreReserve)-time.Second), false)
	if len(cacher.byteReqs) != 0 || stats.Succeeded != 0 {
		t.Fatalf("copies = %d, stats = %+v; want none past the start deadline", len(cacher.byteReqs), stats)
	}
	if len(jobs.requeuedIDs) != 3 {
		t.Fatalf("requeued = %v, want the whole page back in the queue", jobs.requeuedIDs)
	}
}

// waitForBudgetWaiters returns once n callers are queued for budget slots.
func waitForBudgetWaiters(budget *imageWorkBudget, n int) {
	for {
		budget.mu.Lock()
		queued := len(budget.waiting)
		budget.mu.Unlock()
		if queued == n {
			return
		}
		runtime.Gosched()
	}
}

// A manual refresh waits for a budget slot only behind other manual
// refreshes, not behind queued background work.
func TestImageWorkBudgetServesInteractiveCallersFirst(t *testing.T) {
	var budget imageWorkBudget
	budget.set(1)
	held, _ := budget.acquire(context.Background())
	started := make(chan string, 2)
	wait := func(name string, interactive bool) {
		go func() {
			release, err := budget.acquireFor(context.Background(), interactive)
			if err != nil {
				t.Errorf("%s acquire: %v", name, err)
				started <- ""
				return
			}
			started <- name
			release()
		}()
	}
	wait("background", false)
	waitForBudgetWaiters(&budget, 1)
	wait("refresh", true)
	waitForBudgetWaiters(&budget, 2)
	held()
	if first := <-started; first != "refresh" {
		t.Fatalf("first served = %q, want the refresh", first)
	}
	<-started
}

// A refresh on a server without the library mount keeps a local source whose
// copy is still pending, and the remote stand-in it serves meanwhile, rather
// than letting the remote pick take the slot and its queued job. A slot that
// serves nothing yet keeps its source when nothing is offered, too.
func TestRefreshWithoutTheMountKeepsPendingLocalArtwork(t *testing.T) {
	const (
		standIn      = "https://img.example/stand-in.jpg"
		remotePoster = "tmdb://remote-poster.jpg"
	)
	offered := []RemoteImage{{Type: ImagePoster, URL: remotePoster, ProviderID: "tmdb", Rating: 7.5, Language: "en"}}
	for _, tc := range []struct {
		name, path, wantPath string
		images               []RemoteImage
	}{
		{name: "serving a stand-in", path: standIn, wantPath: standIn, images: offered},
		{name: "serving nothing yet", path: "", wantPath: remotePoster, images: offered},
		{name: "serving nothing, nothing offered", path: "", wantPath: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			localSource := "file://" + filepath.Join(t.TempDir(), "missing-mount", "Film", "poster.jpg") + "?v=12-1"
			ctx := withLocalArtworkSearched(context.Background(), localArtworkItem)
			h := newTestFilmHarness(ctx, t, models.MediaItem{PosterPath: tc.path, PosterSourcePath: localSource})
			enqueuer := &recordingImageCacheJobEnqueuer{}
			h.service.SetImageCacheJobEnqueuer(enqueuer)
			h.service.SetAutoCacheImages(true)

			got := mergeTestFilm(ctx, t, h, ModeManualRefresh, tc.images)
			if got.PosterSourcePath != localSource || got.PosterPath != tc.wantPath {
				t.Fatalf("poster = path %q source %q, want path %q and the local source kept", got.PosterPath, got.PosterSourcePath, tc.wantPath)
			}
			for _, job := range enqueuer.inputs {
				if job.ImageType == ImageCacheImagePoster && job.SourcePath != localSource {
					t.Fatalf("queued %q over the pending local poster", job.SourcePath)
				}
			}
		})
	}
}
