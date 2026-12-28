package handlers

import (
	"context"
	"net/http"
	"time"

	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/watchsync"
)

// MaxWatchlistBatchItems caps combined add + remove IDs on watchlist batch mutations.
const MaxWatchlistBatchItems = 100

// PatchWatchlist atomically adds addIDs and removes removeIDs on the acting
// profile's watchlist. Every ID in addIDs must be visible to the viewer
// (including episodes authorized via their parent series); any missing or
// inaccessible add target fails atomically with 404 before any write.
// Removals are access-independent and silent when absent.
func (h *PersonalDataHandler) PatchWatchlist(ctx context.Context, viewer PersonalListViewer, addIDs, removeIDs []string) error {
	store, err := h.storeProvider.ForUser(ctx, viewer.UserID)
	if err != nil {
		return apiError(http.StatusInternalServerError, "internal_error", "Failed to access user store")
	}
	if err := h.ensureAccessibleWatchlistItemsBatch(ctx, addIDs, viewer.Access); err != nil {
		return err
	}

	added, removed, err := applyWatchlistBatchStore(ctx, store, viewer.ProfileID, addIDs, removeIDs)
	// A SQLite edit can commit before PostgreSQL confirms promotion
	// cleanup. Publish the changes that actually committed even then.
	if len(added) > 0 || len(removed) > 0 {
		h.notifyWatchlistBatchChange(ctx, viewer, added, removed)
	}
	if err != nil {
		return apiError(http.StatusInternalServerError, "internal_error", "Failed to update watchlist")
	}
	return nil
}

func applyWatchlistBatchStore(
	ctx context.Context,
	store userstore.UserStore,
	profileID string,
	addIDs, removeIDs []string,
) ([]string, []string, error) {
	now := time.Now().UTC()
	if updater, ok := store.(userstore.WatchlistBatchUpdater); ok {
		return updater.UpdateWatchlistBatch(ctx, profileID, addIDs, removeIDs, now)
	}
	var added, removed []string
	for _, id := range addIDs {
		ok, err := store.AddToWatchlistAt(ctx, profileID, id, now)
		if err != nil {
			return nil, nil, err
		}
		if ok {
			added = append(added, id)
		}
	}
	for _, id := range removeIDs {
		ok, err := store.RemoveFromWatchlist(ctx, profileID, id)
		if err != nil {
			return nil, nil, err
		}
		if ok {
			removed = append(removed, id)
		}
	}
	return added, removed, nil
}

func (h *PersonalDataHandler) ensureAccessibleWatchlistItemsBatch(ctx context.Context, ids []string, access catalog.AccessFilter) *APIError {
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

	var unresolved []string
	for _, id := range ids {
		if !accessible[id] {
			unresolved = append(unresolved, id)
		}
	}
	if len(unresolved) == 0 {
		return nil
	}
	if h.episodeRepo == nil {
		return apiError(http.StatusNotFound, "not_found", "Item not found")
	}

	episodes, err := h.episodeRepo.GetByIDs(ctx, unresolved)
	if err != nil {
		return itemLookupError(ctx, unresolved[0], err)
	}
	if len(episodes) != len(unresolved) {
		return apiError(http.StatusNotFound, "not_found", "Item not found")
	}

	parentSet := make(map[string]struct{}, len(episodes))
	parentIDs := make([]string, 0, len(episodes))
	for _, ep := range episodes {
		if _, seen := parentSet[ep.SeriesID]; !seen {
			parentSet[ep.SeriesID] = struct{}{}
			parentIDs = append(parentIDs, ep.SeriesID)
		}
	}
	accessibleParents, err := h.itemRepo.EnsureAccessibleIDs(ctx, parentIDs, access)
	if err != nil {
		return itemLookupError(ctx, parentIDs[0], err)
	}
	for _, ep := range episodes {
		if !accessibleParents[ep.SeriesID] {
			return apiError(http.StatusNotFound, "not_found", "Item not found")
		}
	}
	return nil
}

func (h *PersonalDataHandler) notifyWatchlistBatchChange(
	ctx context.Context,
	viewer PersonalListViewer,
	added, removed []string,
) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), listChangeNoticeTimeout)
	defer cancel()

	h.dispatchWatchlistBatchEvents(ctx, viewer.UserID, viewer.ProfileID, added, removed)
	notifySignalsChanged(ctx, h.signalsNotifier, viewer.UserID, viewer.ProfileID)

	for _, id := range h.books.withBooks(ctx, added...) {
		member := true
		publishUserStateEvent(ctx, h.EventsHub, viewer.UserID, viewer.ProfileID, id, "", "watchlist", userStateEventState{InWatchlist: &member})
	}
	for _, id := range h.books.withBooks(ctx, removed...) {
		member := false
		publishUserStateEvent(ctx, h.EventsHub, viewer.UserID, viewer.ProfileID, id, "", "watchlist", userStateEventState{InWatchlist: &member})
	}
}

func (h *PersonalDataHandler) dispatchWatchlistBatchEvents(
	ctx context.Context,
	userID int,
	profileID string,
	added, removed []string,
) {
	if h == nil || h.localListDispatcher == nil || h.itemRepo == nil {
		return
	}
	allIDs := make([]string, 0, len(added)+len(removed))
	allIDs = append(allIDs, added...)
	allIDs = append(allIDs, removed...)
	if len(allIDs) == 0 {
		return
	}

	items, err := h.itemRepo.GetByIDs(ctx, allIDs)
	if err != nil {
		return
	}
	byID := make(map[string]*models.MediaItem, len(items))
	for _, item := range items {
		if item != nil {
			byID[item.ContentID] = item
		}
	}

	now := time.Now().UTC()
	buildPayload := func(ids []string) []watchsync.LocalFavorite {
		out := make([]watchsync.LocalFavorite, 0, len(ids))
		for _, id := range ids {
			item := byID[id]
			if item == nil {
				continue
			}
			out = append(out, watchsync.LocalFavorite{
				MediaItemID: item.ContentID,
				Kind:        item.Type,
				Title:       item.Title,
				Year:        item.Year,
				IMDbID:      item.ImdbID,
				TMDBID:      item.TmdbID,
				TVDBID:      item.TvdbID,
				FavoritedAt: now,
			})
		}
		return out
	}

	if addItems := buildPayload(added); len(addItems) > 0 {
		_ = h.localListDispatcher.HandleLocalListEvent(ctx, watchsync.LocalListEvent{
			List: watchsync.ListKindWatchlist, Change: watchsync.ListChangeAdded, UserID: userID, ProfileID: profileID, Items: addItems,
		})
	}
	if removeItems := buildPayload(removed); len(removeItems) > 0 {
		_ = h.localListDispatcher.HandleLocalListEvent(ctx, watchsync.LocalListEvent{
			List: watchsync.ListKindWatchlist, Change: watchsync.ListChangeRemoved, UserID: userID, ProfileID: profileID, Items: removeItems,
		})
	}
}
