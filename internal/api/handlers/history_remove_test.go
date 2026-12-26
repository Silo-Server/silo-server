package handlers

import (
	"context"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// typedItemRepo is a library of titles, each content ID with its type.
type typedItemRepo struct {
	personalDataItemRepository
	types map[string]string
}

func (r typedItemRepo) GetByID(_ context.Context, contentID string) (*models.MediaItem, error) {
	itemType, ok := r.types[contentID]
	if !ok {
		return nil, catalog.ErrItemNotFound
	}
	return &models.MediaItem{ContentID: contentID, Type: itemType}, nil
}

func (r typedItemRepo) EnsureAccessible(context.Context, string, catalog.AccessFilter) error {
	return nil
}

type removalRecorder struct {
	userstore.UserStore
	removed [][]string
}

func (s *removalRecorder) RemoveHistoryWithBookmarks(_ context.Context, _ string, mediaItemIDs, _ []string, _ time.Time) error {
	s.removed = append(s.removed, mediaItemIDs)
	return nil
}

// A title deleted from the library after it was selected must not keep the
// rest of the selection in history, and a title still in the library must not
// be skipped with it. Alone, a deleted title is still not found.
func TestRemoveHistorySkipsMissingTargets(t *testing.T) {
	store := &removalRecorder{}
	h := NewPersonalDataHandler(testUserStoreProvider{store: store}, typedItemRepo{types: map[string]string{
		"movie": "movie", "audiobook": "audiobook", "manga": "manga",
	}})
	remove := func(ids ...string) error {
		targets := make([]HistoryRemovalTarget, 0, len(ids))
		for _, id := range ids {
			targets = append(targets, HistoryRemovalTarget{ContentID: id})
		}
		return h.RemoveHistory(t.Context(), 1, "profile", catalog.AccessFilter{}, targets)
	}

	if err := remove("deleted", "movie", "audiobook", "manga"); err != nil {
		t.Fatalf("removing three titles with a deleted one: %v", err)
	}
	if len(store.removed) != 1 || !slices.Equal(store.removed[0], []string{"movie", "audiobook", "manga"}) {
		t.Fatalf("removed %v, want every title but the deleted one", store.removed)
	}
	if err := remove("deleted"); !isNotFoundError(err) {
		t.Fatalf("removing only a deleted title: %v, want status %d", err, http.StatusNotFound)
	}
	if len(store.removed) != 1 {
		t.Fatalf("removing only a deleted title reached the store: %v", store.removed)
	}
}
