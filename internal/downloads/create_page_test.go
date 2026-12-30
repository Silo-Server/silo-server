package downloads

import (
	"context"

	"github.com/Silo-Server/silo-server/internal/models"
)

type createItemResolver struct{}

func (createItemResolver) GetByID(context.Context, string) (*models.MediaItem, error) {
	return &models.MediaItem{ContentID: "series", Type: "series"}, nil
}
