package adminjob

import (
	"context"

	"github.com/Silo-Server/silo-server/internal/models"
)

// A season or series refresh scans the folder of a present file it holds in
// the library; these find that file.

func (r *ItemRefreshResolver) findSeriesRepresentativeFile(ctx context.Context, seriesID string, libraryID int) (*models.MediaFile, error) {
	episodes, err := r.episodeRepo.ListBySeries(ctx, seriesID)
	if err != nil {
		return nil, err
	}
	for _, episode := range episodes {
		files, fileErr := r.fileRepo.GetByEpisodeID(ctx, episode.ContentID)
		if fileErr != nil {
			return nil, fileErr
		}
		if file, pickErr := firstPresentFileInLibrary(files, libraryID); pickErr == nil {
			return file, nil
		}
	}

	files, err := r.fileRepo.GetByContentID(ctx, seriesID)
	if err != nil {
		return nil, err
	}
	return firstPresentFileInLibrary(files, libraryID)
}

func (r *ItemRefreshResolver) findSeasonRepresentativeFile(ctx context.Context, seriesID string, seasonNumber int, seasonID string, libraryID int) (*models.MediaFile, error) {
	var (
		episodes []*models.Episode
		err      error
	)
	if seasonID != "" {
		episodes, err = r.episodeRepo.ListBySeasonID(ctx, seasonID)
	} else {
		episodes, err = r.episodeRepo.ListBySeason(ctx, seriesID, seasonNumber)
	}
	if err != nil {
		return nil, err
	}
	for _, episode := range episodes {
		files, fileErr := r.fileRepo.GetByEpisodeID(ctx, episode.ContentID)
		if fileErr != nil {
			return nil, fileErr
		}
		if file, pickErr := firstPresentFileInLibrary(files, libraryID); pickErr == nil {
			return file, nil
		}
	}
	return nil, &ScopeResolutionError{
		StatusCode: 409,
		Message:    ErrScopeHasNoFiles.Error(),
	}
}

func firstPresentFileInLibrary(files []*models.MediaFile, libraryID int) (*models.MediaFile, error) {
	for _, file := range files {
		if file == nil || file.MissingSince != nil {
			continue
		}
		if libraryID > 0 && file.MediaFolderID != libraryID {
			continue
		}
		return file, nil
	}
	return nil, &ScopeResolutionError{
		StatusCode: 409,
		Message:    ErrScopeHasNoFiles.Error(),
	}
}
