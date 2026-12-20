package handlers

import (
	"context"
	"net/http"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

// CatalogItemsBatchMaxIDs bounds one POST /api/v2/catalog/items/batch read.
const CatalogItemsBatchMaxIDs = 100

// CatalogItemBatchCard is one hydrated card returned by ItemCardsBatch.
type CatalogItemBatchCard struct {
	Detail        *catalog.ItemDetail
	WatchedCount  *int
	UnplayedCount *int
}

// CatalogItemsBatchResult preserves request order for found cards and lists
// any nonexistent or inaccessible identifiers in MissingIDs.
type CatalogItemsBatchResult struct {
	Items      []CatalogItemBatchCard
	MissingIDs []string
}

// ItemCardsBatch fetches lightweight, viewer-scoped catalog cards for up to
// CatalogItemsBatchMaxIDs unique content identifiers (movies, series, seasons,
// episodes, audiobooks, ebooks, and manga) in request order.
func (h *CatalogResourceHandler) ItemCardsBatch(ctx context.Context, v ItemViewer, ids []string) (CatalogItemsBatchResult, error) {
	if len(ids) == 0 || len(ids) > CatalogItemsBatchMaxIDs {
		return CatalogItemsBatchResult{}, apiError(http.StatusBadRequest, "bad_request", "Expected between 1 and 100 item IDs")
	}
	if h == nil || h.items == nil || h.items.detailSvc == nil {
		return CatalogItemsBatchResult{}, apiError(http.StatusServiceUnavailable, "unavailable", "Catalog items are unavailable")
	}

	details, err := h.items.detailSvc.GetCatalogBatchCardsByIDs(ctx, ids, v.Access)
	if err != nil {
		return CatalogItemsBatchResult{}, apiError(http.StatusInternalServerError, "internal_error", "Failed to load catalog items")
	}

	remaining := make([]string, 0)
	for _, id := range ids {
		if _, ok := details[id]; !ok {
			remaining = append(remaining, id)
		}
	}
	if len(remaining) > 0 {
		h.fillBatchSyntheticSeasons(ctx, v, remaining, details)
	}

	userStates := h.batchResolveCardUserStates(ctx, v, details)
	out := CatalogItemsBatchResult{
		Items:      make([]CatalogItemBatchCard, 0, len(details)),
		MissingIDs: make([]string, 0),
	}
	for _, id := range ids {
		d, ok := details[id]
		if !ok || d == nil {
			out.MissingIDs = append(out.MissingIDs, id)
			continue
		}
		card := CatalogItemBatchCard{Detail: d}
		if st := userStates[id]; st != nil {
			d.UserState = &catalog.ItemUserState{
				Played:        st.Played,
				IsFavorite:    st.IsFavorite,
				InWatchlist:   st.InWatchlist,
				NotInterested: st.NotInterested,
			}
			card.WatchedCount = st.WatchedCount
			card.UnplayedCount = st.UnplayedCount
		}
		out.Items = append(out.Items, card)
	}
	return out, nil
}

func (h *CatalogResourceHandler) fillBatchSyntheticSeasons(ctx context.Context, v ItemViewer, remaining []string, details map[string]*catalog.ItemDetail) {
	for _, id := range remaining {
		if _, found := details[id]; found {
			continue
		}
		if _, _, ok := parseSyntheticSeasonID(id); !ok {
			continue
		}
		if d, err := h.syntheticSeasonDetail(ctx, v, id); err == nil && d != nil {
			details[id] = d
		}
	}
}

func (h *CatalogResourceHandler) batchResolveCardUserStates(ctx context.Context, v ItemViewer, details map[string]*catalog.ItemDetail) map[string]*itemUserStateResponse {
	if len(details) == 0 {
		return nil
	}
	store, profileID, ok := h.items.viewerUserStore(ctx, v)
	if !ok {
		return nil
	}
	mediaItems := make([]*models.MediaItem, 0, len(details))
	for _, d := range details {
		if d != nil {
			mediaItems = append(mediaItems, &models.MediaItem{ContentID: d.ContentID, Type: d.Type})
		}
	}
	states, err := resolveItemUserStatesWithOptions(ctx, store, profileID, h.items.episodeRepo, mediaItems, itemUserStateOptions{
		UserID:             v.accountID(ctx),
		EbookProgressStore: h.items.ebookProgressStore,
	})
	if err != nil {
		return nil
	}
	return states
}
