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

// movieOnlyRepo is a library that holds one movie.
type movieOnlyRepo struct {
	personalDataItemRepository
	id string
}

func (r movieOnlyRepo) GetByID(_ context.Context, contentID string) (*models.MediaItem, error) {
	if contentID != r.id {
		return nil, catalog.ErrItemNotFound
	}
	return &models.MediaItem{ContentID: r.id, Type: "movie"}, nil
}

func (r movieOnlyRepo) EnsureAccessible(context.Context, string, catalog.AccessFilter) error {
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
// rest of the selection in history. Alone, it is still not found.
func TestRemoveHistorySkipsMissingTargets(t *testing.T) {
	store := &removalRecorder{}
	h := NewPersonalDataHandler(testUserStoreProvider{store: store}, movieOnlyRepo{id: "movie"})
	remove := func(ids ...string) error {
		targets := make([]HistoryRemovalTarget, 0, len(ids))
		for _, id := range ids {
			targets = append(targets, HistoryRemovalTarget{ContentID: id})
		}
		return h.RemoveHistory(t.Context(), 1, "profile", catalog.AccessFilter{}, targets)
	}

	if err := remove("deleted", "movie"); err != nil {
		t.Fatalf("removing a movie with a deleted title: %v", err)
	}
	if len(store.removed) != 1 || !slices.Equal(store.removed[0], []string{"movie"}) {
		t.Fatalf("removed %v, want only the movie", store.removed)
	}
	if err := remove("deleted"); !isNotFoundError(err) {
		t.Fatalf("removing only a deleted title: %v, want status %d", err, http.StatusNotFound)
	}
	if len(store.removed) != 1 {
		t.Fatalf("removing only a deleted title reached the store: %v", store.removed)
	}
}
