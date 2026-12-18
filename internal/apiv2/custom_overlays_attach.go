package apiv2

import (
	"context"
	"log/slog"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/api/handlers"
	catalogpkg "github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/overlays"
)

// customOverlayDefinitionsFor lists active server-defined custom overlays for
// getOverlayConfig, omitting broken collection overlays and image refs that
// have been deleted from the overlay image library.
func (reg *Registry) customOverlayDefinitionsFor(ctx context.Context, images []OverlayImage) []CustomOverlayDefinition {
	out := []CustomOverlayDefinition{}
	if reg.deps.CustomOverlays == nil {
		return out
	}
	defs, err := reg.deps.CustomOverlays.ListDefinitions(ctx)
	if err != nil {
		slog.WarnContext(ctx, "listing custom overlay definitions failed", "component", "api", "error", err)
		return out
	}
	liveImageRefs := make(map[string]struct{}, len(images))
	for _, img := range images {
		liveImageRefs[img.Ref] = struct{}{}
	}
	out = make([]CustomOverlayDefinition, 0, len(defs))
	for _, d := range defs {
		if d.Source == overlays.SourceCollection && (d.CollectionID == nil || *d.CollectionID == "") {
			continue
		}
		out = append(out, customOverlayDefinitionOf(d, liveImageRefs))
	}
	return out
}

// attachCustomOverlays enriches a slice of CatalogItem pointers in one batched
// indexed query. Failures degrade cleanly rather than failing card listings.
func (reg *Registry) attachCustomOverlays(ctx context.Context, filter catalogpkg.AccessFilter, cards ...*CatalogItem) {
	if reg.deps.CustomOverlays == nil || len(cards) == 0 {
		return
	}
	ids := make([]string, 0, len(cards))
	for _, card := range cards {
		if card != nil && card.ContentID != "" && (card.Type == "movie" || card.Type == "series") {
			ids = append(ids, card.ContentID)
		}
	}
	if len(ids) == 0 {
		return
	}
	scope := catalogpkg.OverlayAccessScope(filter)
	if viewer, ok := access.GetScope(ctx); ok && filter.AllowedLibraryIDs != nil {
		// A restricted profile can still open the allowed libraries it hid, so
		// rule badges computed across them reveal nothing (ruleLibrariesVisible).
		scope.HiddenLibraryIDs = viewer.HiddenLibraryIDs
	}
	byItem, err := reg.deps.CustomOverlays.ListBadgesForItems(ctx, ids, scope)
	if err != nil {
		slog.WarnContext(ctx, "loading card custom overlays failed", "component", "api", "error", err)
		return
	}
	for _, card := range cards {
		if card == nil {
			continue
		}
		badges := byItem[card.ContentID]
		if len(badges) == 0 {
			continue
		}
		wire := make([]CatalogItemCustomOverlay, len(badges))
		for i, b := range badges {
			wire[i] = CatalogItemCustomOverlay{ID: b.ID, Value: b.Value, Rank: b.Rank}
		}
		card.CustomOverlays = wire
	}
}

// attachCustomOverlaysFromContext resolves the viewer's catalog access filter
// when the caller did not already resolve one, then enriches cards in one batch.
func (reg *Registry) attachCustomOverlaysFromContext(ctx context.Context, cards ...*CatalogItem) {
	if reg.deps.CustomOverlays == nil || len(cards) == 0 {
		return
	}
	var filter catalogpkg.AccessFilter
	if reg.deps.CatalogAccess != nil {
		resolved, err := reg.deps.CatalogAccess.ContextAccessFilter(ctx, handlers.AccessFilterOptions{})
		if err != nil {
			slog.WarnContext(ctx, "resolving catalog access for custom overlays failed", "component", "api", "error", err)
			return
		}
		filter = resolved
	} else {
		filter = handlers.AccessFilterFromContext(ctx, "")
	}
	reg.attachCustomOverlays(ctx, filter, cards...)
}

func attachCustomOverlaysToGroups[T any](reg *Registry, ctx context.Context, groups []T, itemsOf func(*T) []CatalogItem) {
	if reg.deps.CustomOverlays == nil || len(groups) == 0 {
		return
	}
	var ptrs []*CatalogItem
	for i := range groups {
		items := itemsOf(&groups[i])
		for j := range items {
			ptrs = append(ptrs, &items[j])
		}
	}
	reg.attachCustomOverlaysFromContext(ctx, ptrs...)
}

func (reg *Registry) attachCustomOverlaysToSections(ctx context.Context, sections []Section) {
	attachCustomOverlaysToGroups(reg, ctx, sections, func(s *Section) []CatalogItem { return s.Items })
}

func (reg *Registry) attachCustomOverlaysToRecommendationRows(ctx context.Context, rows []RecommendationRow) {
	attachCustomOverlaysToGroups(reg, ctx, rows, func(r *RecommendationRow) []CatalogItem { return r.Items })
}

func catalogItemPtrs(items []CatalogItem) []*CatalogItem {
	ptrs := make([]*CatalogItem, len(items))
	for i := range items {
		ptrs[i] = &items[i]
	}
	return ptrs
}
