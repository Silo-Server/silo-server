package handlers

import (
	"context"
	"net/http"

	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// MaxAllowedTitlesBatchItems caps combined add + remove IDs on PATCH /api/v2/profiles/{id}/allowed-titles.
const MaxAllowedTitlesBatchItems = 100

type titleAllowanceBatchStore interface {
	PatchTitleAllowances(ctx context.Context, m userstore.AllowanceManager, profileID string, addIDs, removeIDs []string) (bool, error)
}

// PatchTitleAllowances atomically allows addIDs and disallows removeIDs for
// profileID. Additions validate all four domains (target maturity limits,
// supported movie/series type, actor visibility, and target library access)
// in batched queries before any write; removals are access-independent.
func (h *TitleAllowanceHandler) PatchTitleAllowances(
	ctx context.Context,
	actor AllowanceActor,
	profileID string,
	addIDs, removeIDs []string,
) error {
	store, manager, err := h.manage(ctx, actor)
	if err != nil {
		return err
	}
	profile, err := targetProfile(ctx, store, profileID)
	if err != nil {
		return err
	}
	if len(addIDs) > 0 {
		if err := h.checkAllowancesBatchFor(ctx, actor, profile, addIDs); err != nil {
			return err
		}
	}

	batchStore, ok := h.allowances.(titleAllowanceBatchStore)
	if !ok {
		return apiError(http.StatusNotImplemented, "capability_unsupported", "Atomic allowed-title batches are unavailable")
	}
	changed, err := batchStore.PatchTitleAllowances(ctx, manager, profileID, addIDs, removeIDs)
	if err != nil {
		return allowanceWriteError(err, "Failed to change the allowed titles")
	}
	h.scopeChanged(ctx, actor.UserID, profileID, changed)
	return nil
}

func (h *TitleAllowanceHandler) checkAllowancesBatchFor(
	ctx context.Context,
	actor AllowanceActor,
	profile *userstore.Profile,
	addIDs []string,
) error {
	if err := requireMaturityLimits(profile); err != nil {
		return err
	}
	for _, id := range addIDs {
		if !auth.ValidTextKey(id) {
			return apiError(http.StatusNotFound, "not_found", "Item not found")
		}
	}

	items, err := h.personal.itemRepo.GetByIDs(ctx, addIDs)
	if err != nil {
		return apiError(http.StatusInternalServerError, "internal_error", "Failed to load catalog items")
	}
	byID := make(map[string]*models.MediaItem, len(items))
	for _, item := range items {
		if item != nil {
			byID[item.ContentID] = item
		}
	}

	for _, id := range addIDs {
		item := byID[id]
		if item == nil {
			if h.isEpisodeOrSeason(ctx, id) {
				return notATitle()
			}
			return apiError(http.StatusNotFound, "not_found", "Item not found")
		}
		if !userstore.AllowableTitleType(item.Type) {
			return notATitle()
		}
	}

	seen, err := h.actorAccess(ctx, actor)
	if err != nil {
		return err
	}
	actorVisible, err := h.personal.itemRepo.EnsureAccessibleIDs(ctx, addIDs, seen)
	if err != nil {
		return apiError(http.StatusInternalServerError, "internal_error", "Failed to check item access")
	}
	for _, id := range addIDs {
		if !actorVisible[id] {
			return apiError(http.StatusNotFound, "not_found", "Item not found")
		}
	}

	scope, err := h.contentScope(ctx, actor.UserID, profile.ID)
	if err != nil {
		return err
	}
	targetReachable, err := h.personal.itemRepo.EnsureAccessibleIDs(ctx, addIDs, libraryOnly(scope))
	if err != nil {
		return apiError(http.StatusInternalServerError, "internal_error", "Failed to check the profile's library access")
	}
	for _, id := range addIDs {
		if !targetReachable[id] {
			return apiError(http.StatusUnprocessableEntity, "no_library_access", "The profile cannot see the library this title is in")
		}
	}
	return nil
}
