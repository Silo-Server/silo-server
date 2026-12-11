package metadata

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/models"
)

// ownedEpisodeRepo lists only the episodes a library holds a file for, as the
// catalog's ListBySeries does.
type ownedEpisodeRepo struct {
	*fakeEpisodeRepo
	owned map[string]bool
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
	persist := func() {
		t.Helper()
		_, err := service.persistSeasonAndEpisodeRows(
			context.Background(), series, map[string]string{"tvdb": "456"}, "en", "en",
			[]SeasonResult{{SeasonNumber: 1, Title: "Season 1"}},
			[]EpisodeResult{
				{ProviderIDs: map[string]string{"tvdb": "e1"}, SeasonNumber: 1, EpisodeNumber: 1, Title: "One", StillPath: "file:///media/Show/S01E01-thumb.jpg"},
				{ProviderIDs: map[string]string{"tvdb": "e2"}, SeasonNumber: 1, EpisodeNumber: 2, Title: "Two", StillPath: "file:///media/Show/S01E02-thumb.jpg"},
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
	service.enqueueOwnedEpisodeStills(context.Background(), seriesID, nil)

	if got, want := stillJobEpisodes(enqueuer.inputs), []int{1, 2}; !slices.Equal(got, want) {
		t.Fatalf("still jobs after linking for episodes %v, want %v", got, want)
	}
	for _, in := range enqueuer.inputs {
		if in.SeriesID != seriesID || in.SourcePath == "" || !in.RequeueSucceeded {
			t.Fatalf("still job %+v, want series %s with a source and requeue", in, seriesID)
		}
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
