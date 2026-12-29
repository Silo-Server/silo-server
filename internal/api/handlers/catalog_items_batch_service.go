package handlers

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"slices"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// CatalogItemsBatchMaxIDs bounds one POST /api/v2/catalog/items/batch read.
const CatalogItemsBatchMaxIDs = 100

// CatalogItemBatchCard is one hydrated card returned by ItemCardsBatch.
type CatalogItemBatchCard struct {
	Detail        *catalog.ItemDetail
	WatchedCount  *int
	UnplayedCount *int
	// Book is set on the card of a book.
	Book *BookCardView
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

	details, err := h.loadBatchCards(ctx, v, ids)
	if err != nil {
		return CatalogItemsBatchResult{}, apiError(http.StatusInternalServerError, "internal_error", "Failed to load catalog items")
	}
	userStates, err := h.resolveBatchCardState(ctx, v, details)
	if err != nil {
		return CatalogItemsBatchResult{}, apiError(http.StatusInternalServerError, "internal_error", "Failed to load catalog item state")
	}
	books := h.batchBookCards(ctx, v, batchCardItems(details))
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
		card := CatalogItemBatchCard{Detail: d, Book: books[id].unlessPlayed(userStates[id])}
		if card.Book != nil {
			d.PlayContentID = card.Book.PlayContentID
		}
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
		// A synthetic season has no season_id to join against. Its detail
		// already counted episodes by series and season number instead.
		if rollup := d.SeasonUserData; rollup != nil && d.UserState != nil {
			d.UserState.Played = rollup.Played
			if !rollup.Played {
				card.WatchedCount = &rollup.WatchedCount
				card.UnplayedCount = &rollup.UnplayedCount
			}
		}
		out.Items = append(out.Items, card)
	}
	return out, nil
}

// As in individual reads, library_id selects presentation. Retry only
// misses together, preserving the viewer's library and maturity limits.
func (h *CatalogResourceHandler) loadBatchCards(ctx context.Context, v ItemViewer, ids []string) (map[string]*catalog.ItemDetail, error) {
	details, err := h.items.detailSvc.GetCatalogBatchCardsByIDs(ctx, ids, v.Access)
	if v.Access.PresentationLibraryID != nil && errors.Is(err, catalog.ErrItemNotFound) {
		v.Access = v.Access.WithoutPresentationLibrary()
		details, err = h.items.detailSvc.GetCatalogBatchCardsByIDs(ctx, ids, v.Access)
	}
	if err != nil {
		return nil, err
	}
	if v.Access.PresentationLibraryID != nil && len(details) < len(ids) {
		var missing []string
		for _, id := range ids {
			if details[id] == nil {
				missing = append(missing, id)
			}
		}
		fallback, err := h.items.detailSvc.GetCatalogBatchCardsByIDs(ctx, missing, v.Access.WithoutPresentationLibrary())
		if err != nil {
			return nil, err
		}
		maps.Copy(details, fallback)
	}
	for _, id := range ids {
		if details[id] != nil {
			continue
		}
		if _, _, ok := parseSyntheticSeasonID(id); !ok {
			continue
		}
		d, err := h.syntheticSeasonDetail(ctx, v, id)
		if errors.Is(err, catalog.ErrItemNotFound) && v.Access.PresentationLibraryID != nil {
			plain := v
			plain.Access = v.Access.WithoutPresentationLibrary()
			d, err = h.syntheticSeasonDetail(ctx, plain, id)
		}
		if errors.Is(err, catalog.ErrItemNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		// Detail reads tolerate missing progress. A batch must not report
		// an unplayed season when the profile's progress could not be read.
		if d.SeasonUserData == nil && h.items.storeProvider != nil {
			return nil, errors.New("synthetic season progress unavailable")
		}
		details[id] = d
	}
	return details, nil
}

func (h *CatalogResourceHandler) resolveBatchCardState(ctx context.Context, v ItemViewer, details map[string]*catalog.ItemDetail) (map[string]*itemUserStateResponse, error) {
	if len(details) == 0 {
		return nil, nil
	}
	userID := v.accountID(ctx)
	var store userstore.UserStore
	if h.items.storeProvider != nil {
		var err error
		store, err = h.items.storeProvider.ForUser(ctx, userID)
		if err != nil {
			return nil, err
		}
		if store == nil {
			return nil, errors.New("catalog viewer store unavailable")
		}
	}
	var parents []catalog.PlayableTargetInput
	var watchlistIDs []string
	for _, d := range details {
		if d == nil {
			continue
		}
		if store != nil && h.promotesWatchlist(v, d) {
			watchlistIDs = append(watchlistIDs, d.ContentID)
		}
		if d.Type == itemTypeSeries || d.Type == itemTypeSeason {
			parents = append(parents, catalog.PlayableTargetInput{
				ContentID: d.ContentID, Type: d.Type, SeriesID: d.SeriesID, SeasonNumber: d.SeasonNumber,
			})
		}
	}

	// Series and seasons need the viewer's next playable episode. Resolve
	// them together using the same store and access rules as the cards.
	if len(parents) > 0 {
		targets := h.items.optionalPlayableTargets(ctx, catalog.PlayableTargetQuery{
			UserID: userID, ProfileID: v.ProfileID, Access: v.Access, Items: parents, ProgressStore: store,
		})
		for _, parent := range parents {
			target := targets[parent.Key()]
			d := details[parent.ContentID]
			d.PlayContentID = target.ContentID
			d.PlaySeasonNumber = target.SeasonNumber
		}
	}
	if len(watchlistIDs) > 0 {
		access := v.Access
		access.UserID, access.ProfileID = userID, v.ProfileID
		h.watchlistPromoter.PromoteWatchlistItems(ctx, access, watchlistIDs)
	}
	return resolveItemUserStatesWithOptions(ctx, store, v.ProfileID, h.items.episodeRepo, batchCardItems(details), itemUserStateOptions{
		UserID:             userID,
		EbookProgressStore: h.items.ebookProgressStore,
		Books:              h.items.books,
	})
}

// batchBookCards describes the books among items. Like every title of a batch, a
// book that is not in the library the batch names is read as if none were named.
func (h *CatalogResourceHandler) batchBookCards(ctx context.Context, v ItemViewer, items []*models.MediaItem) map[string]*BookCardView {
	progress := h.items.editionProgressStore(ctx, v.accountID(ctx), v.ProfileID)
	cards := h.items.books.bookCards(ctx, items, nil, v.Access, progress)
	elsewhere := slices.DeleteFunc(slices.Clone(items), func(item *models.MediaItem) bool { return cards[item.ContentID] != nil })
	if !v.Access.ScopeFilesToLibrary || len(elsewhere) == 0 {
		return cards
	}
	if cards == nil {
		cards = make(map[string]*BookCardView, len(elsewhere))
	}
	maps.Copy(cards, h.items.books.bookCards(ctx, elsewhere, nil, v.Access.WithoutPresentationLibrary(), progress))
	return cards
}

// batchCardItems are the items of details as far as their cards need them.
func batchCardItems(details map[string]*catalog.ItemDetail) []*models.MediaItem {
	items := make([]*models.MediaItem, 0, len(details))
	for _, d := range details {
		if d != nil {
			items = append(items, &models.MediaItem{ContentID: d.ContentID, Type: d.Type})
		}
	}
	return items
}
