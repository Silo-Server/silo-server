package apiv2

import (
	"context"

	"github.com/Silo-Server/silo-server/internal/collections/templates"
)

func (f *fakeAdminCollections) AdminCollectionTemplateCatalog(context.Context) templates.Catalog {
	panic("unused")
}
