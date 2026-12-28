package catalog

import (
	"context"

	"github.com/Silo-Server/silo-server/internal/models"
)

// noFileVersions is a FileVersionFetcher for items without files.
type noFileVersions struct{}

func (noFileVersions) GetByContentID(context.Context, string) ([]*models.MediaFile, error) {
	return nil, nil
}

func (noFileVersions) GetByEpisodeID(context.Context, string) ([]*models.MediaFile, error) {
	return nil, nil
}
