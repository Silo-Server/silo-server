package apiv2

import (
	"context"
	"net/http"
	"sort"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// fakePersonalLists keeps one profile's favorites in order, newest first,
// and resolves a card for every entry the catalog "has" (the entries whose
// id is not in missing).
type fakePersonalLists struct {
	favorites []userstore.Favorite
	watchlist []userstore.WatchlistEntry
	missing   map[string]bool
	err       error
	viewers   []handlers.PersonalListViewer
	limits    []int
}

// listKeyAfter reports whether the row's key sorts strictly after the
// cursor key in (added_at DESC, media_item_id DESC) order, i.e. is smaller.
func listKeyAfter(row, after userstore.ListKey) bool {
	if row.AddedAt != after.AddedAt {
		return row.AddedAt < after.AddedAt
	}
	return row.MediaItemID < after.MediaItemID
}

// keysetPage models the store's ORDER BY added_at DESC, media_item_id DESC
// LIMIT over rows of one profile, resuming strictly after the key.
func keysetPage[E any](rows []E, profileID string, keyOf func(E) userstore.ListKey, rowProfile func(E) string, after *userstore.ListKey, limit int) []E {
	var matches []E
	for _, e := range rows {
		if rowProfile(e) != profileID {
			continue
		}
		if after != nil && !listKeyAfter(keyOf(e), *after) {
			continue
		}
		matches = append(matches, e)
	}
	sort.SliceStable(matches, func(i, j int) bool {
		return listKeyAfter(keyOf(matches[j]), keyOf(matches[i]))
	})
	if len(matches) > limit {
		matches = matches[:limit]
	}
	return matches
}

func (f *fakePersonalLists) ListFavoritesPage(_ context.Context, viewer handlers.PersonalListViewer, after *userstore.ListKey, limit int) ([]userstore.Favorite, []handlers.CollectionItemView, error) {
	f.viewers = append(f.viewers, viewer)
	f.limits = append(f.limits, limit)
	if f.err != nil {
		return nil, nil, f.err
	}
	page := keysetPage(f.favorites, viewer.ProfileID,
		func(e userstore.Favorite) userstore.ListKey {
			return userstore.ListKey{AddedAt: e.AddedAt, MediaItemID: e.MediaItemID}
		},
		func(e userstore.Favorite) string { return e.ProfileID }, after, limit)
	cards := make([]handlers.CollectionItemView, 0, len(page))
	for _, e := range page {
		cards = append(cards, handlers.CollectionItemView{ContentID: e.MediaItemID, Type: "movie", Title: "Title " + e.MediaItemID, Status: "matched"})
	}
	return page, cards, nil
}

// VisibleItemIDs reports every id the catalog "has" as visible.
func (f *fakePersonalLists) VisibleItemIDs(_ context.Context, _ handlers.PersonalListViewer, ids []string) (map[string]bool, error) {
	if f.err != nil {
		return nil, f.err
	}
	visible := make(map[string]bool, len(ids))
	for _, id := range ids {
		visible[id] = !f.missing[id]
	}
	return visible, nil
}

// ResolveCards resolves a series card for every id the catalog "has".
func (f *fakePersonalLists) ResolveCards(_ context.Context, viewer handlers.PersonalListViewer, ids []string) ([]handlers.CollectionItemView, error) {
	f.viewers = append(f.viewers, viewer)
	if f.err != nil {
		return nil, f.err
	}
	cards := make([]handlers.CollectionItemView, 0, len(ids))
	for _, id := range ids {
		cards = append(cards, handlers.CollectionItemView{ContentID: id, Type: "series", Title: "Title " + id, Status: "matched"})
	}
	return cards, nil
}

func (f *fakePersonalLists) GetFavorite(_ context.Context, viewer handlers.PersonalListViewer, itemID string) (userstore.Favorite, bool, error) {
	if f.err != nil {
		return userstore.Favorite{}, false, f.err
	}
	if f.missing[itemID] {
		return userstore.Favorite{}, false, &handlers.APIError{Status: http.StatusNotFound, Code: "not_found", Message: "Item not found"}
	}
	for _, e := range f.favorites {
		if e.ProfileID == viewer.ProfileID && e.MediaItemID == itemID {
			return e, true, nil
		}
	}
	return userstore.Favorite{}, false, nil
}

func (f *fakePersonalLists) AddFavorite(_ context.Context, viewer handlers.PersonalListViewer, itemID string) error {
	if f.err != nil {
		return f.err
	}
	if f.missing[itemID] {
		return &handlers.APIError{Status: http.StatusNotFound, Code: "not_found", Message: "Item not found"}
	}
	f.favorites = append([]userstore.Favorite{{ProfileID: viewer.ProfileID, MediaItemID: itemID, AddedAt: "2026-01-03T00:00:00Z"}}, f.favorites...)
	return nil
}

func (f *fakePersonalLists) RemoveFavorite(_ context.Context, viewer handlers.PersonalListViewer, itemID string) error {
	panic("unused")
}

func (f *fakePersonalLists) PatchFavorites(ctx context.Context, viewer handlers.PersonalListViewer, addIDs, removeIDs []string) error {
	panic("unused")
}

func (f *fakePersonalLists) ListWatchlistPage(_ context.Context, viewer handlers.PersonalListViewer, after *userstore.ListKey, limit int) ([]userstore.WatchlistEntry, []handlers.CollectionItemView, error) {
	f.viewers = append(f.viewers, viewer)
	f.limits = append(f.limits, limit)
	if f.err != nil {
		return nil, nil, f.err
	}
	page := keysetPage(f.watchlist, viewer.ProfileID,
		func(e userstore.WatchlistEntry) userstore.ListKey {
			return userstore.ListKey{AddedAt: e.AddedAt, MediaItemID: e.MediaItemID}
		},
		func(e userstore.WatchlistEntry) string { return e.ProfileID }, after, limit)
	cards := make([]handlers.CollectionItemView, 0, len(page))
	for _, e := range page {
		cards = append(cards, handlers.CollectionItemView{ContentID: e.MediaItemID, Type: "series", Title: "Title " + e.MediaItemID, Status: "matched"})
	}
	return page, cards, nil
}

func (f *fakePersonalLists) GetWatchlistEntry(_ context.Context, viewer handlers.PersonalListViewer, itemID string) (userstore.WatchlistEntry, bool, error) {
	if f.err != nil {
		return userstore.WatchlistEntry{}, false, f.err
	}
	for _, e := range f.watchlist {
		if e.ProfileID == viewer.ProfileID && e.MediaItemID == itemID {
			return e, true, nil
		}
	}
	return userstore.WatchlistEntry{}, false, nil
}

func (f *fakePersonalLists) AddToWatchlist(_ context.Context, viewer handlers.PersonalListViewer, itemID string) error {
	if f.err != nil {
		return f.err
	}
	if f.missing[itemID] {
		return &handlers.APIError{Status: http.StatusNotFound, Code: "not_found", Message: "Item not found"}
	}
	f.watchlist = append([]userstore.WatchlistEntry{{ProfileID: viewer.ProfileID, MediaItemID: itemID, AddedAt: "2026-01-03T00:00:00Z"}}, f.watchlist...)
	return nil
}

func (f *fakePersonalLists) RemoveFromWatchlist(_ context.Context, viewer handlers.PersonalListViewer, itemID string, withdraw userstore.WatchlistWithdrawal) (bool, error) {
	for i, e := range f.watchlist {
		if e.ProfileID != viewer.ProfileID || e.MediaItemID != itemID {
			continue
		}
		if withdraw != nil {
			if err := withdraw(func() (bool, error) { return false, nil }); err != nil {
				return false, err
			}
		}
		f.watchlist = append(f.watchlist[:i], f.watchlist[i+1:]...)
		return true, nil
	}
	return false, nil
}

func (f *fakePersonalLists) PatchWatchlist(ctx context.Context, viewer handlers.PersonalListViewer, addIDs, removeIDs []string) error {
	panic("unused")
}

func favoriteRows() []userstore.Favorite {
	return []userstore.Favorite{
		{ProfileID: "p-owner", MediaItemID: "movie:c", AddedAt: "2026-01-02T03:04:05Z"},
		{ProfileID: "p-owner", MediaItemID: "movie:b", AddedAt: "2026-01-01T00:00:00Z"},
		{ProfileID: "p-owner", MediaItemID: "movie:a", AddedAt: "2025-12-31T00:00:00Z"},
		{ProfileID: "p-other", MediaItemID: "movie:z", AddedAt: "2025-12-30T00:00:00Z"},
	}
}

func favoritesDeps(lists *fakePersonalLists) Dependencies {
	deps := pilotDeps(nil, nil)
	deps.PersonalLists = lists
	return deps
}
