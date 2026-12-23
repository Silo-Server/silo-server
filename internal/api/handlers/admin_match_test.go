package handlers

import (
	"context"

	"github.com/Silo-Server/silo-server/internal/metadata"
	"github.com/Silo-Server/silo-server/internal/models"
)

// --- Fakes ---

type fakeMatchMetadataService struct {
	retryID       string
	splitChoice   *metadata.SeriesMatchTarget
	searchResults []metadata.MatchCandidate
	searchErr     error
	processResult *metadata.ProcessResult
	processErr    error
	lastProcess   metadata.ProcessRequest
}

func (f *fakeMatchMetadataService) SearchAndNormalize(_ context.Context, _ metadata.SearchQuery, _ int) ([]metadata.MatchCandidate, error) {
	return f.searchResults, f.searchErr
}

func (f *fakeMatchMetadataService) Process(_ context.Context, req metadata.ProcessRequest) (*metadata.ProcessResult, error) {
	f.lastProcess = req
	return f.processResult, f.processErr
}

func (f *fakeMatchMetadataService) PrepareSeriesMatch(_ context.Context, _ *models.MediaItem, _ int, _ []int, ids map[string]string) (*metadata.SeriesMatchTarget, error) {
	if ids["meta"] != "" {
		return f.splitChoice, nil
	}
	return nil, nil
}

func (f *fakeMatchMetadataService) RequestMatchRefresh(_ context.Context, id string, _ int) {
	f.retryID = id
}
