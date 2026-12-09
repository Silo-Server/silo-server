package historyimport

import (
	"context"

	"github.com/Silo-Server/silo-server/internal/models"
)

type startupIdentityItems struct{}

func (startupIdentityItems) GetByID(context.Context, string) (*models.MediaItem, error) {
	return &models.MediaItem{ContentID: "movie", Type: "movie"}, nil
}

type startupIdentityProviders struct{}

func (startupIdentityProviders) GetByContentID(context.Context, string) ([]*models.MediaItemProviderID, error) {
	return []*models.MediaItemProviderID{{ContentID: "movie", ItemType: "movie", Provider: "imdb", ProviderID: "tt1234567"}}, nil
}
func (startupIdentityProviders) FindContentIDByProviderIDs(context.Context, map[string]string, string, string) (string, error) {
	return "movie", nil
}
