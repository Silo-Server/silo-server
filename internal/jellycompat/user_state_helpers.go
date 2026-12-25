package jellycompat

import (
	"context"
	"math"
	"net/http"
	"strings"
)

func normalizeContentIDs(contentIDs []string) []string {
	if len(contentIDs) == 0 {
		return nil
	}

	result := make([]string, 0, len(contentIDs))
	seen := make(map[string]struct{}, len(contentIDs))
	for _, contentID := range contentIDs {
		if contentID == "" {
			continue
		}
		if _, ok := seen[contentID]; ok {
			continue
		}
		seen[contentID] = struct{}{}
		result = append(result, contentID)
	}
	return result
}

func resolveFavoritesForContentIDs(ctx context.Context, session *Session, userData UserDataService, contentIDs []string) (map[string]bool, error) {
	if userData == nil {
		return map[string]bool{}, nil
	}

	normalized := normalizeContentIDs(contentIDs)
	if len(normalized) == 0 {
		return map[string]bool{}, nil
	}

	favorites, err := userData.ListFavoritesByMediaItems(ctx, session, normalized)
	if err != nil {
		return nil, err
	}
	if favorites == nil {
		return map[string]bool{}, nil
	}
	return favorites, nil
}

func resolveProgressForContentIDs(ctx context.Context, session *Session, userData UserDataService, contentIDs []string) (map[string]*upstreamProgress, error) {
	if userData == nil {
		return map[string]*upstreamProgress{}, nil
	}

	normalized := normalizeContentIDs(contentIDs)
	if len(normalized) == 0 {
		return map[string]*upstreamProgress{}, nil
	}

	progress, err := userData.ListProgressByMediaItems(ctx, session, normalized)
	if err != nil {
		return nil, err
	}
	if progress == nil {
		return map[string]*upstreamProgress{}, nil
	}
	return progress, nil
}

func resolveUserStateForContentIDs(ctx context.Context, session *Session, userData UserDataService, contentIDs []string) (map[string]bool, map[string]*upstreamProgress, error) {
	favorites, err := resolveFavoritesForContentIDs(ctx, session, userData, contentIDs)
	if err != nil {
		return nil, nil, err
	}
	progress, err := resolveProgressForContentIDs(ctx, session, userData, contentIDs)
	if err != nil {
		return nil, nil, err
	}
	return favorites, progress, nil
}

// asksToExcludeFavorites reports whether the request sends IsFavorite=false,
// which asks for everything but favorites. As in Jellyfin, Filters=IsFavorite
// wins.
func asksToExcludeFavorites(r *http.Request) bool {
	q := newCaseInsensitiveQuery(r.URL.Query())
	return strings.EqualFold(strings.TrimSpace(q.Get("IsFavorite")), "false") && !hasFilter(strings.Join(q.Values("Filters"), ","), "IsFavorite")
}

// favoriteIDs returns the content IDs of all the profile's favorites.
func (h *ItemsHandler) favoriteIDs(ctx context.Context, session *Session) ([]string, error) {
	if h.storeProvider == nil {
		return nil, nil
	}
	store, err := h.storeProvider.ForUser(ctx, session.StreamAppUserID)
	if err != nil {
		return nil, err
	}
	favorites, err := store.ListFavorites(ctx, session.ProfileID, math.MaxInt32, 0)
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(favorites))
	for _, favorite := range favorites {
		ids = append(ids, favorite.MediaItemID)
	}
	return ids, nil
}

// canExcludeFavorites reports whether /Items applies IsFavorite=false to this
// request. Applying it sends the request to the catalog browse. There a resume
// list would show titles dismissed from Continue Watching again, and a
// collection, or a search or played list without a type filter, would lose its
// episodes, so those ignore it.
func (q itemsQuery) canExcludeFavorites() bool {
	return q.parentCollectionID == "" && !q.isResumable &&
		(q.hasItemTypeFilter || (q.searchTerm == "" && (q.isPlayed == nil || !*q.isPlayed)))
}
