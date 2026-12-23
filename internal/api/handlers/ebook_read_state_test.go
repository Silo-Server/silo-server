package handlers

import (
	"context"

	"github.com/Silo-Server/silo-server/internal/models"
)

// fakeEbookFileProvider implements EpisodeFileProvider for ebook file lookups.
type fakeEbookFileProvider struct {
	files map[string][]*models.MediaFile
	err   error
}

func (f *fakeEbookFileProvider) GetByContentID(_ context.Context, contentID string) ([]*models.MediaFile, error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.files[contentID], nil
}

func (f *fakeEbookFileProvider) GetByEpisodeID(context.Context, string) ([]*models.MediaFile, error) {
	return nil, nil
}

func (f *fakeEbookFileProvider) ListByContentIDs(context.Context, []string) (map[string][]*models.MediaFile, error) {
	return nil, nil
}
