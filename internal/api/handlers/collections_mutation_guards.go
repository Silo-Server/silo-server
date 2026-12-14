package handlers

import (
	"context"
	"net/http"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

type collectionMutationItemReader interface {
	GetByIDsWithAccess(context.Context, []string, catalog.AccessFilter) ([]*models.MediaItem, error)
}

// A guessed catalog identifier must not create membership for an item outside
// the selected viewer's library or rating scope. Both native transports pass
// the scope populated by their authentication/profile middleware; an
// administrator acting on another account's profile passes that profile's.
func (h *CollectionHandler) requireVisibleCollectionItem(ctx context.Context, itemID string, viewer catalog.AccessFilter) error {
	visible, err := h.visibleCollectionItems(ctx, []string{itemID}, viewer)
	if err != nil {
		return err
	}
	if !visible[itemID] {
		return apiError(http.StatusNotFound, "not_found", "Item not found")
	}
	return nil
}

// visibleCollectionItems answers which of itemIDs exist within viewer's
// access, in one read.
func (h *CollectionHandler) visibleCollectionItems(ctx context.Context, itemIDs []string, viewer catalog.AccessFilter) (map[string]bool, error) {
	reader, err := h.itemReader()
	if err != nil {
		return nil, err
	}
	items, err := reader.GetByIDsWithAccess(ctx, itemIDs, viewer)
	if err != nil {
		return nil, apiError(http.StatusInternalServerError, "internal_error", "Failed to check collection item access")
	}
	visible := make(map[string]bool, len(items))
	for _, item := range items {
		if item != nil {
			visible[item.ContentID] = true
		}
	}
	return visible, nil
}

// itemReader reads catalog items under an access filter: the injected reader,
// else the catalog behind the executor.
func (h *CollectionHandler) itemReader() (collectionMutationItemReader, error) {
	if h.ItemReader != nil {
		return h.ItemReader, nil
	}
	if h.Executor != nil && h.Executor.Pool != nil {
		return catalog.NewItemRepository(h.Executor.Pool), nil
	}
	return nil, apiError(http.StatusServiceUnavailable, "unavailable", "Catalog access is unavailable")
}
