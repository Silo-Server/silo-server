package handlers

import (
	"context"
	"errors"
	"net/http"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// CollectionBatchSkipNotFound is why a batch add left a title out: it does
// not exist or the profile cannot access it. The two are one reason, as the
// single add answers both with 404, so the answer never tells a title the
// profile cannot see from one that does not exist.
const CollectionBatchSkipNotFound = "not_found"

// PersonalCollectionBatchSkip is a title a batch add left out, and why.
type PersonalCollectionBatchSkip struct {
	ItemID string
	Reason string
}

// PersonalCollectionBatchAddView is a batch add's outcome for each title, in
// the order the request named them.
type PersonalCollectionBatchAddView struct {
	Added          []string
	AlreadyPresent []string
	Skipped        []PersonalCollectionBatchSkip
}

// AddPersonalCollectionItemsWithAccess adds itemIDs to profileID's manual
// collection collectionID, after its last title and in the order given, with
// the checks AddPersonalCollectionItemWithAccess makes for one title: the
// profile must have created the collection (403), the collection must be
// manual (409), and each title must be one access reaches. A title outside
// access is skipped rather than failing the rest; a title the collection
// already holds is left where it is. The accepted titles are written in one
// store transaction. itemIDs must not repeat; the caller refuses repeats.
func (h *CollectionHandler) AddPersonalCollectionItemsWithAccess(ctx context.Context, userID int, profileID, collectionID string, itemIDs []string, access catalog.AccessFilter) (PersonalCollectionBatchAddView, error) {
	var none PersonalCollectionBatchAddView
	if collectionID == "" || len(itemIDs) == 0 {
		return none, apiError(http.StatusBadRequest, "bad_request", "Collection ID and item IDs are required")
	}
	store, collection, err := h.personalCollectionStore(ctx, userID, profileID, collectionID, true)
	if err != nil {
		return none, err
	}
	if collection.CollectionType != collectionManagementModeManual {
		return none, apiError(http.StatusConflict, "collection_not_manual", "Only manual collection membership can be edited")
	}
	appender, ok := store.(userstore.CollectionItemsAppender)
	if !ok {
		return none, apiError(http.StatusServiceUnavailable, "unavailable", "Adding several titles at once is unavailable")
	}
	visible, err := h.visibleCollectionItems(ctx, itemIDs, access)
	if err != nil {
		return none, err
	}

	out := PersonalCollectionBatchAddView{Added: []string{}, AlreadyPresent: []string{}, Skipped: []PersonalCollectionBatchSkip{}}
	accepted := make([]string, 0, len(itemIDs))
	for _, id := range itemIDs {
		if visible[id] {
			accepted = append(accepted, id)
		} else {
			out.Skipped = append(out.Skipped, PersonalCollectionBatchSkip{ItemID: id, Reason: CollectionBatchSkipNotFound})
		}
	}
	if len(accepted) == 0 {
		return out, nil
	}
	added, err := appender.AppendCollectionItems(ctx, collectionID, accepted)
	if errors.Is(err, userstore.ErrCollectionNotFound) {
		return none, apiError(http.StatusNotFound, "not_found", "Collection not found")
	}
	if err != nil {
		return none, apiError(http.StatusInternalServerError, "internal_error", "Failed to add items to collection")
	}
	isAdded := make(map[string]bool, len(added))
	for _, id := range added {
		isAdded[id] = true
	}
	for _, id := range accepted {
		if isAdded[id] {
			out.Added = append(out.Added, id)
		} else {
			out.AlreadyPresent = append(out.AlreadyPresent, id)
		}
	}
	if len(added) > 0 {
		h.refreshCollage(store, userID, collection, access)
	}
	return out, nil
}

// ListPersonalCollectionSortPreferences lists the collection sort
// preferences profileID saved, ordered by kind then collection id, keeping
// only those SetPersonalCollectionSortPreference would accept again under
// access: the profile's watchlist and favorites, and the collections it can
// still open. A preference on a collection it can no longer open stays
// stored, unused, and returns to the list when access does.
func (h *CollectionHandler) ListPersonalCollectionSortPreferences(ctx context.Context, userID int, profileID string, access catalog.AccessFilter) ([]CollectionSortPreferenceResponse, error) {
	store, err := h.storeProvider.ForUser(ctx, userID)
	if err != nil {
		return nil, apiError(http.StatusInternalServerError, "internal_error", "Failed to access user store")
	}
	lister, ok := store.(userstore.CollectionSortPreferenceLister)
	if !ok {
		return nil, apiError(http.StatusServiceUnavailable, "unavailable", "Listing sort preferences is unavailable")
	}
	prefs, err := lister.ListCollectionSortPreferences(ctx, profileID)
	if err != nil {
		return nil, apiError(http.StatusInternalServerError, "internal_error", "Failed to list sort preferences")
	}
	out := make([]CollectionSortPreferenceResponse, 0, len(prefs))
	for _, p := range prefs {
		openable, err := h.sortPreferenceTargetOpenable(ctx, profileID, access, store, p.CollectionKind, p.CollectionID)
		if err != nil {
			return nil, apiError(http.StatusInternalServerError, "internal_error", "Failed to list sort preferences")
		}
		if !openable {
			continue
		}
		out = append(out, CollectionSortPreferenceResponse{
			CollectionKind: p.CollectionKind,
			CollectionID:   p.CollectionID,
			Field:          p.SortField,
			Order:          p.SortOrder,
		})
	}
	return out, nil
}
