package apiv2

import (
	"context"
	"net/http"

	catalogpkg "github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/imagesize"
)

// CatalogCustomTagService lists the custom tags on the titles a viewer can
// see. *catalog.ItemRepository implements it.
type CatalogCustomTagService interface {
	ListCustomTags(context.Context, catalogpkg.AccessFilter) ([]catalogpkg.CustomTagCount, error)
}

// CatalogCustomTag is one custom tag and how many titles carry it.
type CatalogCustomTag struct {
	Tag        string `json:"tag" doc:"The tag in its most used spelling; tags that differ only in case are one tag" example:"Gore"`
	TitleCount int    `json:"title_count" doc:"How many movies and series the caller can see that carry the tag" example:"11"`
}

// CatalogCustomTagCollectionOutput is the listCatalogCustomTags response.
type CatalogCustomTagCollectionOutput struct {
	Body Collection[CatalogCustomTag]
}

func registerCatalogCustomTags(reg *Registry) {
	op := viewerOperation(humaOp(http.MethodGet, Prefix+"/catalog/custom-tags", "listCatalogCustomTags", "catalog",
		"The custom tags on the movies and series the caller can see, most used first, for the metadata editor and a profile's excluded_tags."))
	Register(reg, withOrigins(op, grantedCatalogRead), reg.listCatalogCustomTags)
}

func (reg *Registry) listCatalogCustomTags(ctx context.Context, _ *struct{}) (*CatalogCustomTagCollectionOutput, error) {
	if reg.deps.CatalogCustomTags == nil {
		return nil, unavailable("custom tags")
	}
	viewer, p := reg.itemViewer(ctx, imagesize.Request{}, "", "")
	if p != nil {
		return nil, p
	}
	tags, err := reg.deps.CatalogCustomTags.ListCustomTags(ctx, viewer.Access)
	if err != nil {
		return nil, err
	}
	items := make([]CatalogCustomTag, len(tags))
	for i, tag := range tags {
		items[i] = CatalogCustomTag{Tag: tag.Tag, TitleCount: tag.TitleCount}
	}
	return &CatalogCustomTagCollectionOutput{Body: NewCollection(items)}, nil
}
