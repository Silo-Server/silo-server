package handlers

import (
	"context"
	"net/http"
	"time"

	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// MaxNotInterestedBatchItems caps combined add + remove IDs on PATCH /api/v2/not-interested.
const MaxNotInterestedBatchItems = 100

// PatchNotInterested atomically marks addIDs and unmarks removeIDs as Not
// interested for the acting profile. Every ID in addIDs must be an accessible
// movie or series: accessible non-movie/series items (such as episodes,
// seasons, or books) fail atomically with 422, and unknown or inaccessible
// items fail atomically with 404 before any write. Removals are
// access-independent.
func (h *PersonalDataHandler) PatchNotInterested(ctx context.Context, viewer PersonalListViewer, addIDs, removeIDs []string) error {
	store, err := h.storeProvider.ForUser(ctx, viewer.UserID)
	if err != nil {
		return apiError(http.StatusInternalServerError, "internal_error", "Failed to access user store")
	}
	if err := h.validateNotInterestedBatchAdds(ctx, addIDs, viewer.Access); err != nil {
		return err
	}

	added, removed, err := applyNotInterestedBatchStore(ctx, store, viewer.ProfileID, addIDs, removeIDs)
	if err != nil {
		return apiError(http.StatusInternalServerError, "internal_error", "Failed to update Not interested")
	}
	if len(added) > 0 || len(removed) > 0 {
		h.notifyNotInterestedBatchChange(ctx, viewer, added, removed)
	}
	return nil
}

func (h *PersonalDataHandler) validateNotInterestedBatchAdds(ctx context.Context, ids []string, access catalog.AccessFilter) *APIError {
	if h.itemRepo == nil || len(ids) == 0 {
		return nil
	}
	for _, id := range ids {
		if !auth.ValidTextKey(id) {
			return apiError(http.StatusNotFound, "not_found", "Item not found")
		}
	}

	accessible, err := h.itemRepo.EnsureAccessibleIDs(ctx, ids, access)
	if err != nil {
		return itemLookupError(ctx, ids[0], err)
	}
	items, err := h.itemRepo.GetByIDs(ctx, ids)
	if err != nil {
		return itemLookupError(ctx, ids[0], err)
	}
	byID := make(map[string]*models.MediaItem, len(items))
	for _, item := range items {
		if item != nil {
			byID[item.ContentID] = item
		}
	}

	var unresolved []string
	for _, id := range ids {
		if accessible[id] {
			item := byID[id]
			if item == nil {
				return apiError(http.StatusNotFound, "not_found", "Item not found")
			}
			if item.Type != itemTypeMovie && item.Type != itemTypeSeries {
				return apiError(http.StatusUnprocessableEntity, "validation_failed", "Only a movie or series can be marked Not interested")
			}
			continue
		}
		unresolved = append(unresolved, id)
	}
	if len(unresolved) == 0 {
		return nil
	}
	// Distinguish accessible episodes/seasons (422) from unknown/hidden items (404).
	if h.anyAccessibleEpisodeOrSeason(ctx, unresolved, access) {
		return apiError(http.StatusUnprocessableEntity, "validation_failed", "Only a movie or series can be marked Not interested")
	}
	return apiError(http.StatusNotFound, "not_found", "Item not found")
}

func (h *PersonalDataHandler) anyAccessibleEpisodeOrSeason(ctx context.Context, ids []string, access catalog.AccessFilter) bool {
	parentSet := make(map[string]struct{})
	if h.episodeRepo != nil {
		if episodes, err := h.episodeRepo.GetByIDs(ctx, ids); err == nil {
			for _, ep := range episodes {
				parentSet[ep.SeriesID] = struct{}{}
			}
		}
	}
	if h.seasonRepo != nil {
		for _, id := range ids {
			if season, err := h.seasonRepo.GetByID(ctx, id); err == nil && season != nil {
				parentSet[season.SeriesID] = struct{}{}
			}
		}
	}
	if len(parentSet) == 0 {
		return false
	}
	parentIDs := make([]string, 0, len(parentSet))
	for id := range parentSet {
		parentIDs = append(parentIDs, id)
	}
	accessibleParents, err := h.itemRepo.EnsureAccessibleIDs(ctx, parentIDs, access)
	return err == nil && len(accessibleParents) > 0
}

func applyNotInterestedBatchStore(
	ctx context.Context,
	store userstore.UserStore,
	profileID string,
	addIDs, removeIDs []string,
) ([]string, []string, error) {
	now := time.Now().UTC()
	if updater, ok := store.(userstore.NotInterestedBatchUpdater); ok {
		return updater.UpdateNotInterestedBatch(ctx, profileID, addIDs, removeIDs, now)
	}
	var added, removed []string
	for _, id := range addIDs {
		ok, err := store.MarkNotInterested(ctx, profileID, id)
		if err != nil {
			return nil, nil, err
		}
		if ok {
			added = append(added, id)
		}
	}
	for _, id := range removeIDs {
		ok, err := store.UnmarkNotInterested(ctx, profileID, id)
		if err != nil {
			return nil, nil, err
		}
		if ok {
			removed = append(removed, id)
		}
	}
	return added, removed, nil
}

func (h *PersonalDataHandler) notifyNotInterestedBatchChange(ctx context.Context, viewer PersonalListViewer, added, removed []string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), listChangeNoticeTimeout)
	defer cancel()
	notifySignalsChanged(ctx, h.signalsNotifier, viewer.UserID, viewer.ProfileID)
	for _, id := range h.books.withBooks(ctx, added...) {
		marked := true
		publishUserStateEvent(ctx, h.EventsHub, viewer.UserID, viewer.ProfileID, id, "", "not_interested", userStateEventState{NotInterested: &marked})
	}
	for _, id := range h.books.withBooks(ctx, removed...) {
		marked := false
		publishUserStateEvent(ctx, h.EventsHub, viewer.UserID, viewer.ProfileID, id, "", "not_interested", userStateEventState{NotInterested: &marked})
	}
}
