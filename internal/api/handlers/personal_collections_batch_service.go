package handlers

import (
	"context"
	"errors"
	"net/http"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// PersonalCollectionMaxPatchItems bounds combined add and remove entries in
// one personal collection patch, matching admin profile batch adds.
const PersonalCollectionMaxPatchItems = 500

// PatchPersonalCollectionItemsWithAccess atomically adds addIDs and removes
// removeIDs on profileID's manual personal collection. Every added item must be
// visible under access or the entire request answers 404 without writing.
// Removals require no access check and never disclose whether a hidden item
// was previously stored.
func (h *CollectionHandler) PatchPersonalCollectionItemsWithAccess(
	ctx context.Context,
	userID int,
	profileID, collectionID string,
	addIDs, removeIDs []string,
	access catalog.AccessFilter,
) error {
	if collectionID == "" || len(addIDs)+len(removeIDs) == 0 {
		return apiError(http.StatusBadRequest, "bad_request", "Collection ID and at least one item ID are required")
	}
	store, collection, err := h.personalCollectionStore(ctx, userID, profileID, collectionID, true)
	if err != nil {
		return err
	}
	if collection.CollectionType != collectionManagementModeManual {
		return apiError(http.StatusConflict, "collection_not_manual", "Only manual collection membership can be edited")
	}
	patcher, ok := store.(userstore.CollectionItemsPatcher)
	if !ok {
		return apiError(http.StatusServiceUnavailable, "unavailable", "Patching several titles at once is unavailable")
	}
	if len(addIDs) > 0 {
		visible, err := h.visibleCollectionItems(ctx, addIDs, access)
		if err != nil {
			return err
		}
		for _, id := range addIDs {
			if !visible[id] {
				return apiError(http.StatusNotFound, "not_found", "Item not found")
			}
		}
	}
	addedCount, removedCount, err := patcher.PatchCollectionItems(ctx, collectionID, addIDs, removeIDs)
	if errors.Is(err, userstore.ErrCollectionNotFound) {
		return apiError(http.StatusNotFound, "not_found", "Collection not found")
	}
	if err != nil {
		return apiError(http.StatusInternalServerError, "internal_error", "Failed to update collection items")
	}
	if addedCount > 0 || removedCount > 0 {
		h.refreshCollage(store, userID, collection, access)
	}
	return nil
}
