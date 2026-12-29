package adminjob

import (
	"context"
	"errors"
	"testing"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

type resetGuardItemRepo struct{ itemRefreshItemRepo }

func (resetGuardItemRepo) GetByID(context.Context, string) (*models.MediaItem, error) {
	return nil, catalog.ErrItemNotFound
}

type resetGuardSeasonRepo struct{ season *models.Season }

func (r resetGuardSeasonRepo) GetByID(_ context.Context, id string) (*models.Season, error) {
	if r.season != nil && r.season.ContentID == id {
		return r.season, nil
	}
	return nil, catalog.ErrSeasonNotFound
}

func (r resetGuardSeasonRepo) GetBySeriesAndNumber(context.Context, string, int) (*models.Season, error) {
	return nil, catalog.ErrSeasonNotFound
}

type resetGuardEpisodeRepo struct {
	itemRefreshTestEpisodeRepo
	episode *models.Episode
}

func (r resetGuardEpisodeRepo) GetByID(_ context.Context, id string) (*models.Episode, error) {
	if r.episode.ContentID == id {
		return r.episode, nil
	}
	return nil, catalog.ErrEpisodeNotFound
}

func (r resetGuardEpisodeRepo) ListBySeasonID(context.Context, string) ([]*models.Episode, error) {
	return []*models.Episode{r.episode}, nil
}

type resetGuardFileRepo struct {
	itemRefreshTestFileRepo
	file *models.MediaFile
}

func (r resetGuardFileRepo) GetByEpisodeID(context.Context, string) ([]*models.MediaFile, error) {
	return []*models.MediaFile{r.file}, nil
}

// A reset of a season or episode resolves only when the reset guard accepts
// it, asked about the series and the library of the file the job would scan;
// other modes never ask.
func TestItemRefreshResolverGuardsChildResets(t *testing.T) {
	t.Parallel()
	refused := errors.New("refused")
	episode := &models.Episode{ContentID: "episode-1", SeriesID: "series-1", SeasonID: "season-1", SeasonNumber: 1, EpisodeNumber: 1}
	resolver := NewItemRefreshResolver(
		resetGuardItemRepo{},
		resetGuardSeasonRepo{season: &models.Season{ContentID: "season-1", SeriesID: "series-1", SeasonNumber: 1}},
		&resetGuardEpisodeRepo{episode: episode},
		&itemRefreshTestFolderRepo{folder: &models.MediaFolder{ID: 3}},
		&resetGuardFileRepo{file: &models.MediaFile{MediaFolderID: 3, FilePath: "/media/show/Season 01/Show - S01E01.mkv"}},
	)
	type call struct {
		seriesID string
		folderID int
	}
	var calls []call
	resolver.SetResetGuard(func(_ context.Context, seriesID string, folderID int) error {
		calls = append(calls, call{seriesID, folderID})
		return refused
	})
	ctx := context.Background()
	for _, id := range []string{"season-1", "episode-1"} {
		if _, err := resolver.ResolveScope(ctx, id, 0, ItemRefreshModeReset); !errors.Is(err, refused) {
			t.Fatalf("reset of %s: err = %v, want the guard's refusal", id, err)
		}
		if _, err := resolver.ResolveScope(ctx, id, 0, ItemRefreshModeQuick); err != nil {
			t.Fatalf("quick refresh of %s: %v", id, err)
		}
	}
	want := []call{{"series-1", 3}, {"series-1", 3}}
	if len(calls) != len(want) || calls[0] != want[0] || calls[1] != want[1] {
		t.Fatalf("guard calls = %+v, want %+v", calls, want)
	}
}
