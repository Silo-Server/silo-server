package apiv2

import (
	"context"
	"log/slog"
	"net/http"

	catalogpkg "github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/imagesize"
)

// CatalogCustomTagService lists the custom tags on the titles a viewer can
// see. *catalog.ItemRepository implements it.
type CatalogCustomTagService interface {
	ListCustomTags(context.Context, catalogpkg.AccessFilter) ([]catalogpkg.FacetValue, error)
}

// CatalogCustomTag is one custom tag and how many titles carry it.
type CatalogCustomTag struct {
	Tag        string `json:"tag" doc:"The tag, normalized as stored: trimmed, inner whitespace collapsed, case-folded to lowercase, in NFC" example:"gore"`
	TitleCount int    `json:"title_count" doc:"How many movies and series the caller can see that carry the tag" example:"11"`
}

// CatalogCustomTagCollectionOutput is the listCatalogCustomTags response.
type CatalogCustomTagCollectionOutput struct {
	Body Collection[CatalogCustomTag]
}

func registerCatalogCustomTags(reg *Registry) {
	op := viewerOperation(humaOp(http.MethodGet, Prefix+"/catalog/custom-tags", "listCatalogCustomTags", "catalog",
		"The custom tags on the movies and series the caller can see, most used first, for the metadata editor and a profile's excluded_tags."))
	Register(reg, withOrigins(op, grantedRefusedCustomTags), reg.listCatalogCustomTags)
}

// grantedRefusedCustomTags keeps the list from a session another app's key
// opened: its only readers are the metadata editor and the household's
// profile editor, which such a session cannot use (grantedRefusedCatalogEdit,
// grantedRefusedHousehold), so it would only hand curator labels to the app.
var grantedRefusedCustomTags = grantedApp(decideRefused(
	"refused by decision: the tag list serves the metadata and profile editors, which such a session cannot use"))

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
		slog.ErrorContext(ctx, "apiv2: listing custom tags failed", "component", "apiv2", "error", err)
		return nil, NewProblem(TypeInternalError, "An unexpected error occurred.")
	}
	items := make([]CatalogCustomTag, len(tags))
	for i, tag := range tags {
		items[i] = CatalogCustomTag{Tag: tag.Value, TitleCount: tag.Count}
	}
	return &CatalogCustomTagCollectionOutput{Body: NewCollection(items)}, nil
}
