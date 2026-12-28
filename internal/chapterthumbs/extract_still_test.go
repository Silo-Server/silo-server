package chapterthumbs

import (
	"context"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/nodesource"
)

type fakeFileGranter struct{}

func (fakeFileGranter) ForFile(context.Context, int, *models.MediaFile) (string, error) {
	return "grant-token", nil
}

var _ nodesource.FileGranter = fakeFileGranter{}
