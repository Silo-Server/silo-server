package metadata

import (
	"context"
	"slices"
	"testing"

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
		_, _, err := service.persistSeasonAndEpisodeRows(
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

	// An old copy remains visible while the source changes. The file
	// disappears before the new still is queued, then returns during
	// another write. Both the link and the refresh must compare sources.
	episodeRepo.episodes[episodeKey(seriesID, 1, 2)].StillPath = "cached/old.webp"
	delete(owned.owned, episodeTwo)
	secondStill = "tvdb://stills/replacement.jpg"
	enqueuer.inputs = nil
	persist()
	if got := stillJobEpisodes(enqueuer.inputs); !slices.Equal(got, []int{1}) {
		t.Fatalf("still jobs while episode 2 has no file = %v", got)
	}
	checkSource := func(want string) {
		t.Helper()
		if !slices.ContainsFunc(enqueuer.inputs, func(in EnqueueImageCacheJobInput) bool {
			return in.TargetContentID == episodeTwo && in.SourcePath == want && !in.RequeueSucceeded
		}) {
			t.Fatalf("missing source check for %s: %+v", want, enqueuer.inputs)
		}
	}
	previous := secondStill
	secondStill = "tvdb://stills/latest.jpg"
	enqueuer.inputs = nil
	owned.beforeWrite = func() {
		owned.owned[episodeTwo] = true
		service.enqueueOwnedEpisodeStills(t.Context(), seriesID)
	}
	persist()
	checkSource(previous)
	checkSource(secondStill)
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
