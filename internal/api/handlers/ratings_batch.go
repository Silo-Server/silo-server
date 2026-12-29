package handlers

import (
	"context"
	"net/http"

	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/watchsync"
)

// MaxRatingBatchItems caps combined set + remove items on PATCH /api/v2/ratings.
const MaxRatingBatchItems = 100

type ratingsBatchRepository interface {
	PatchBatch(ctx context.Context, userID int, profileID string, set []catalog.RatingBatchEntry, removeIDs []string) error
}

// PatchRatings atomically sets ratings for set entries and removes ratings for
// removeIDs on one profile. Every ID in set must be visible to the viewer;
// missing or inaccessible targets fail atomically with 404 before any write.
// Removals are access-independent. After commit, recommendation signals are
// refreshed once and one batched provider rating event is dispatched.
func (h *RatingsHandler) PatchRatings(
	ctx context.Context,
	userID int,
	profileID string,
	access catalog.AccessFilter,
	set []catalog.RatingBatchEntry,
	removeIDs []string,
) error {
	if len(set) > 0 {
		setIDs := make([]string, 0, len(set))
		for _, entry := range set {
			if !auth.ValidTextKey(entry.MediaItemID) {
				return apiError(http.StatusNotFound, "not_found", "Item not found")
			}
			setIDs = append(setIDs, entry.MediaItemID)
		}
		accessible, err := h.itemRepo.EnsureAccessibleIDs(ctx, setIDs, access)
		if err != nil {
			return itemLookupError(ctx, setIDs[0], err)
		}
		for _, id := range setIDs {
			if !accessible[id] {
				return apiError(http.StatusNotFound, "not_found", "Item not found")
			}
		}
	}

	if err := h.applyRatingsPatch(ctx, userID, profileID, set, removeIDs); err != nil {
		return apiError(http.StatusInternalServerError, "internal_error", "Failed to update ratings")
	}

	notifySignalsChanged(ctx, h.signalsNotifier, userID, profileID)
	if h.ratingDispatcher != nil {
		affected := make([]string, 0, len(set)+len(removeIDs))
		for _, entry := range set {
			affected = append(affected, entry.MediaItemID)
		}
		affected = append(affected, removeIDs...)
		if len(affected) > 0 {
			_ = h.ratingDispatcher.HandleLocalRatingEvent(ctx, watchsync.LocalRatingEvent{
				UserID:       userID,
				ProfileID:    profileID,
				MediaItemIDs: affected,
			})
		}
	}
	return nil
}

func (h *RatingsHandler) applyRatingsPatch(
	ctx context.Context,
	userID int,
	profileID string,
	set []catalog.RatingBatchEntry,
	removeIDs []string,
) error {
	if batchRepo, ok := h.ratingsRepo.(ratingsBatchRepository); ok {
		return batchRepo.PatchBatch(ctx, userID, profileID, set, removeIDs)
	}
	for _, entry := range set {
		if err := h.ratingsRepo.Set(ctx, userID, profileID, entry.MediaItemID, entry.Score); err != nil {
			return err
		}
	}
	for _, id := range removeIDs {
		if err := h.ratingsRepo.Delete(ctx, userID, profileID, id); err != nil {
			return err
		}
	}
	return nil
}
