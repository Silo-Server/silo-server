package metadata

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/models"
)

// ownedEpisodeRepo lists only the episodes a library holds a file for, as the
// catalog's ListBySeries does.
type ownedEpisodeRepo struct {
	*fakeEpisodeRepo
	owned       map[string]bool
	beforeWrite func()
}

func (r *ownedEpisodeRepo) BulkUpsert(ctx context.Context, seriesID string, episodes []*models.Episode) error {
	if r.beforeWrite != nil {
		r.beforeWrite()
	}
	return r.fakeEpisodeRepo.BulkUpsert(ctx, seriesID, episodes)
}

func (r *ownedEpisodeRepo) ListBySeries(ctx context.Context, seriesID string) ([]*models.Episode, error) {
	all, err := r.fakeEpisodeRepo.ListBySeries(ctx, seriesID)
	if err != nil {
		return nil, err
	}
	var owned []*models.Episode
	for _, episode := range all {
		if r.owned[episode.ContentID] {
			owned = append(owned, episode)
		}
	}
	return owned, nil
}

func stillJobEpisodes(inputs []EnqueueImageCacheJobInput) []int {
	var numbers []int
	for _, in := range inputs {
		if in.TargetType == ImageCacheTargetEpisode && in.EpisodeNumber != nil {
			numbers = append(numbers, *in.EpisodeNumber)
		}
	}
	slices.Sort(numbers)
	return numbers
}

// A provider lists episodes the user has no file for. Their rows are stored,
// but only owned episodes queue a still download; an episode that gains a file
// afterwards queues it then.
func TestPersistQueuesStillsOnlyForOwnedEpisodes(t *testing.T) {
	const seriesID = "series-tvdb-456"
	service, _, _, episodeRepo := newSeasonEpisodeServiceForTest(seriesID)
	owned := &ownedEpisodeRepo{fakeEpisodeRepo: episodeRepo, owned: map[string]bool{}}
	service.episodeRepo = owned
	enqueuer := &recordingImageCacheJobEnqueuer{}
	service.SetAutoCacheImages(true)
	service.SetImageCacheJobEnqueuer(enqueuer)

	episodeOne, err := deriveEpisodeContentID(seriesID, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	owned.owned[episodeOne] = true

	series := &models.MediaItem{ContentID: seriesID, Type: "series", TvdbID: "456"}
	secondStill := "file:///media/Show/S01E02-thumb.jpg"
	persist := func() {
		t.Helper()
		_, err := service.persistSeasonAndEpisodeRows(
			context.Background(), series, map[string]string{"tvdb": "456"}, "en", "en",
			[]SeasonResult{{SeasonNumber: 1, Title: "Season 1"}},
			[]EpisodeResult{
				{ProviderIDs: map[string]string{"tvdb": "e1"}, SeasonNumber: 1, EpisodeNumber: 1, Title: "One", StillPath: "file:///media/Show/S01E01-thumb.jpg"},
				{ProviderIDs: map[string]string{"tvdb": "e2"}, SeasonNumber: 1, EpisodeNumber: 2, Title: "Two", StillPath: secondStill},
			},
			MergeFillEmpty,
		)
		if err != nil {
			t.Fatal(err)
		}
	}
	persist()

	if got, want := stillJobEpisodes(enqueuer.inputs), []int{1}; !slices.Equal(got, want) {
		t.Fatalf("still jobs for episodes %v, want %v", got, want)
	}
	if len(episodeRepo.episodes) != 2 {
		t.Fatalf("stored %d episodes, want both provider episodes", len(episodeRepo.episodes))
	}

	// A file links to episode 2 later.
	episodeTwo, err := deriveEpisodeContentID(seriesID, 1, 2)
	if err != nil {
		t.Fatal(err)
	}
	owned.owned[episodeTwo] = true
	enqueuer.inputs = nil
	service.enqueueOwnedEpisodeStills(context.Background(), seriesID)

	if got, want := stillJobEpisodes(enqueuer.inputs), []int{1, 2}; !slices.Equal(got, want) {
		t.Fatalf("still jobs after linking for episodes %v, want %v", got, want)
	}
	for _, in := range enqueuer.inputs {
		if in.SeriesID != seriesID || in.SourcePath == "" || !in.RequeueSucceeded {
			t.Fatalf("still job %+v, want series %s with a source and requeue", in, seriesID)
		}
	}

	// Episode 2 loses its last file. Its old cache entry must not hide
	// the new provider still when it gains a file again.
	stored := episodeRepo.episodes[episodeKey(seriesID, 1, 2)]
	stored.StillPath, stored.StillThumbhash = "cached/old.webp", "old"
	delete(owned.owned, episodeTwo)
	secondStill = "tvdb://stills/replacement.jpg"
	enqueuer.inputs = nil
	persist()
	if got := stillJobEpisodes(enqueuer.inputs); !slices.Equal(got, []int{1}) {
		t.Fatalf("still jobs while episode 2 has no file = %v", got)
	}
	owned.owned[episodeTwo] = true
	enqueuer.inputs = nil
	service.enqueueOwnedEpisodeStills(t.Context(), seriesID)
	checkReplacement := func(requireRequeue bool) {
		t.Helper()
		if !slices.ContainsFunc(enqueuer.inputs, func(in EnqueueImageCacheJobInput) bool {
			return in.TargetContentID == episodeTwo && in.SourcePath == secondStill && (!requireRequeue || in.RequeueSucceeded)
		}) {
			t.Fatalf("missing replacement %s after link change: %+v", secondStill, enqueuer.inputs)
		}
	}
	checkReplacement(true)

	// The link can also finish after the refresh reads ownership but
	// before it saves the new source. The link sees the old cached still.
	delete(owned.owned, episodeTwo)
	episodeRepo.episodes[episodeKey(seriesID, 1, 2)].StillPath = "cached/replacement.webp"
	secondStill = "tvdb://stills/new.jpg"
	enqueuer.inputs = nil
	owned.beforeWrite = func() {
		owned.owned[episodeTwo] = true
		service.enqueueOwnedEpisodeStills(t.Context(), seriesID)
	}
	persist()
	checkReplacement(false)

	// A link can also disappear after the refresh decides to
	// keep serving the cached still until the replacement arrives.
	episodeRepo.episodes[episodeKey(seriesID, 1, 2)].StillPath = "cached/new.webp"
	secondStill = "tvdb://stills/latest.jpg"
	owned.beforeWrite = func() { delete(owned.owned, episodeTwo) }
	enqueuer.inputs = nil
	persist()
	owned.owned[episodeTwo] = true
	service.enqueueOwnedEpisodeStills(t.Context(), seriesID)
	checkReplacement(false)
}

type flakyImageCacheJobEnqueuer struct {
	recordingImageCacheJobEnqueuer
	failNext bool
}

func (f *flakyImageCacheJobEnqueuer) EnqueueBatch(ctx context.Context, inputs []EnqueueImageCacheJobInput) (int, error) {
	if f.failNext {
		f.failNext = false
		return 0, errors.New("transient enqueue failure")
	}
	return f.recordingImageCacheJobEnqueuer.EnqueueBatch(ctx, inputs)
}

type emptyUnlinkedFileRepo struct {
	*fakeFileRepo
}

var _ EpisodeLinker = (*emptyUnlinkedFileRepo)(nil)

func (r *emptyUnlinkedFileRepo) UpdateEpisodeLink(context.Context, int, string, string, int, int) error {
	return nil
}

func (r *emptyUnlinkedFileRepo) ListBySeriesUnlinked(context.Context, string) ([]*models.MediaFile, error) {
	return nil, nil
}

// If enqueueSeriesChildImages fails after linking, a later ensure call still
// retries the missing still job even when the episode is already owned and no
// unlinked files remain, while skipping episodes whose still is already cached.
func TestEnsureSeriesEpisodeLinksRetriesFailedStillEnqueue(t *testing.T) {
	const seriesID = "series-tvdb-789"
	service, _, _, episodeRepo := newSeasonEpisodeServiceForTest(seriesID)
	owned := &ownedEpisodeRepo{fakeEpisodeRepo: episodeRepo, owned: map[string]bool{}}
	service.episodeRepo = owned
	service.fileRepo = &emptyUnlinkedFileRepo{fakeFileRepo: newFakeFileRepo()}
	enqueuer := &flakyImageCacheJobEnqueuer{failNext: true}
	service.SetAutoCacheImages(true)
	service.SetImageCacheJobEnqueuer(enqueuer)

	ep1, err := deriveEpisodeContentID(seriesID, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	ep2, err := deriveEpisodeContentID(seriesID, 1, 2)
	if err != nil {
		t.Fatal(err)
	}
	episodeRepo.episodes[ep1] = &models.Episode{
		ContentID:       ep1,
		SeriesID:        seriesID,
		SeasonNumber:    1,
		EpisodeNumber:   1,
		StillPath:       "/api/v2/images/cached/ep1.webp",
		StillSourcePath: "file:///media/Show/S01E01-thumb.jpg",
	}
	episodeRepo.episodes[ep2] = &models.Episode{
		ContentID:       ep2,
		SeriesID:        seriesID,
		SeasonNumber:    1,
		EpisodeNumber:   2,
		StillPath:       "file:///media/Show/S01E02-thumb.jpg",
		StillSourcePath: "file:///media/Show/S01E02-thumb.jpg",
	}
	owned.owned[ep1] = true
	owned.owned[ep2] = true

	// First pass: EnqueueBatch fails transiently; ep2 remains owned and uncached.
	if err := service.ensureSeriesEpisodeLinksCore(context.Background(), seriesID); err != nil {
		t.Fatalf("first ensureSeriesEpisodeLinksCore: %v", err)
	}
	if len(enqueuer.inputs) != 0 {
		t.Fatalf("first pass queued %d jobs despite transient failure, want 0", len(enqueuer.inputs))
	}

	// Second pass: no unlinked files remain and ep2 is already owned, yet its
	// uncached still is retried while already-cached ep1 is skipped.
	if err := service.ensureSeriesEpisodeLinksCore(context.Background(), seriesID); err != nil {
		t.Fatalf("second ensureSeriesEpisodeLinksCore: %v", err)
	}
	if got, want := stillJobEpisodes(enqueuer.inputs), []int{2}; !slices.Equal(got, want) {
		t.Fatalf("retried still jobs = %v, want %v", got, want)
	}
}

// batchedDebtRepo counts the bulk calls the series sweep makes.
type batchedDebtRepo struct {
	*fakeRefreshDebtRepo
	countCalls   int
	successCalls int
	written      []RefreshDebtSuccess
}

func (r *batchedDebtRepo) GetTargetAttemptCounts(_ context.Context, _ string, ids []string) (map[string]int, error) {
	r.countCalls++
	counts := make(map[string]int, len(ids))
	counts[ids[0]] = 2
	return counts, nil
}

func (r *batchedDebtRepo) MarkTargetSuccessMany(_ context.Context, _ string, entries []RefreshDebtSuccess) error {
	r.successCalls++
	r.written = append(r.written, entries...)
	return nil
}

// The series sweep reads attempt counts and writes debt for all its incomplete
// episodes in one statement each, not two per episode.
func TestSyncVisibleEpisodeRefreshDebtsBatchesTheSeries(t *testing.T) {
	service := &MetadataService{}
	repo := &batchedDebtRepo{fakeRefreshDebtRepo: newFakeRefreshDebtRepo()}
	service.refreshDebtRepo = repo
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	episodes := []*models.Episode{
		{ContentID: "ep-1", SeasonNumber: 1, EpisodeNumber: 1},
		{ContentID: "ep-2", SeasonNumber: 1, EpisodeNumber: 2},
		{ContentID: "ep-3", SeasonNumber: 1, EpisodeNumber: 3},
	}

	service.syncVisibleEpisodeRefreshDebts(context.Background(), "series", episodes, now)

	if repo.countCalls != 1 || repo.successCalls != 1 {
		t.Fatalf("bulk calls = %d reads, %d writes, want 1 each", repo.countCalls, repo.successCalls)
	}
	if len(repo.written) != 3 {
		t.Fatalf("wrote %d episodes, want 3", len(repo.written))
	}
	if len(repo.debts) != 0 {
		t.Fatalf("per-episode writes happened: %v", repo.debts)
	}
	for _, entry := range repo.written {
		if entry.ReasonMask != RefreshDebtReasonEpisodeIncomplete {
			t.Fatalf("entry %+v, want the episode-incomplete reason", entry)
		}
	}
}
