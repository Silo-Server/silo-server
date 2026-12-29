package handlers

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/cache"
	"github.com/Silo-Server/silo-server/internal/catalog"
)

// MaxAdminCustomTagsBatchItems caps item_ids on PATCH /api/v2/admin/items/custom-tags.
const MaxAdminCustomTagsBatchItems = 100

// AdminCustomTagsBatchResult reports the committed outcome of a custom-tags batch.
type AdminCustomTagsBatchResult struct {
	Updated   int
	Unchanged int
}

// PatchAdminItemsCustomTags atomically adds and/or removes normalized custom
// tags across up to 100 movies or series inside a single curation-authorized
// transaction.
func (h *AdminHandler) PatchAdminItemsCustomTags(
	ctx context.Context,
	itemIDs, addRaw, removeRaw []string,
) (AdminCustomTagsBatchResult, error) {
	if h == nil || h.DetailSvc == nil {
		return AdminCustomTagsBatchResult{}, apiError(http.StatusServiceUnavailable, "unavailable", "Catalog metadata is not configured")
	}
	if len(addRaw) > access.MaxCustomTags {
		return AdminCustomTagsBatchResult{}, fieldError("add", fmt.Sprintf("add holds at most %d tags", access.MaxCustomTags))
	}
	if len(removeRaw) > access.MaxCustomTags {
		return AdminCustomTagsBatchResult{}, fieldError("remove", fmt.Sprintf("remove holds at most %d tags", access.MaxCustomTags))
	}

	normAdd, apiErr := normalizeTagsField("add", addRaw)
	if apiErr != nil {
		return AdminCustomTagsBatchResult{}, apiErr
	}
	normRemove, apiErr := normalizeTagsField("remove", removeRaw)
	if apiErr != nil {
		return AdminCustomTagsBatchResult{}, apiErr
	}
	if len(normAdd) == 0 && len(normRemove) == 0 {
		return AdminCustomTagsBatchResult{}, fieldError("body", "Provide at least one non-empty tag in add or remove")
	}

	addSet := make(map[string]struct{}, len(normAdd))
	for _, tag := range normAdd {
		addSet[tag] = struct{}{}
	}
	for _, tag := range normRemove {
		if _, overlap := addSet[tag]; overlap {
			return AdminCustomTagsBatchResult{}, fieldError("remove", fmt.Sprintf("Tag %q cannot appear in both add and remove", tag))
		}
	}

	if !access.HasMetadataCurationAuthorizer(ctx) {
		if scope, ok := access.MetadataCurationScopeFrom(ctx); ok {
			ctx = access.WithMetadataCurationAuthorizer(ctx, scope.Authorizer())
		}
	}
	changedIDs, unchanged, err := h.DetailSvc.PatchMediaItemsCustomTags(ctx, itemIDs, normAdd, normRemove)
	if err != nil {
		switch {
		case errors.Is(err, access.ErrMetadataCurationScope):
			return AdminCustomTagsBatchResult{}, metadataCurationForbidden()
		case errors.Is(err, catalog.ErrItemNotFound):
			return AdminCustomTagsBatchResult{}, apiError(http.StatusNotFound, "not_found", "Item not found")
		case errors.Is(err, catalog.ErrCustomTagsUnsupported):
			return AdminCustomTagsBatchResult{}, customTagsUnsupported()
		case errors.Is(err, catalog.ErrCustomTagsBoundExceeded):
			return AdminCustomTagsBatchResult{}, fieldError("add", fmt.Sprintf("Applying these tags would exceed the limit of %d custom tags on one or more items", access.MaxCustomTags))
		default:
			slog.ErrorContext(ctx, "admin: patch custom tags batch failed", "component", "api", "items", len(itemIDs), "error", err)
			return AdminCustomTagsBatchResult{}, apiError(http.StatusInternalServerError, "internal_error", "Failed to update custom tags")
		}
	}

	for _, contentID := range changedIDs {
		if h.EventBus != nil {
			_ = h.EventBus.Publish(ctx, cache.ChannelAdmin, cache.Event{Type: cache.EventItemUpdated, Payload: contentID})
		}
		publishCatalogItemChanged(ctx, h.EventBus, contentID)
		if h.RealtimeHub != nil {
			publishEventMetadataUpdate(ctx, h.RealtimeHub.EventsHub(), 0, contentID)
		}
	}
	return AdminCustomTagsBatchResult{Updated: len(changedIDs), Unchanged: unchanged}, nil
}
