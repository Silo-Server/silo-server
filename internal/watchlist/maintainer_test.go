package watchlist

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/watchsync"
)

type fakeStore struct {
	removeWatched bool
	watchlist     map[string]bool
	removed       []string
	failRemove    map[string]bool
}

func (f *fakeStore) RemoveWatchedFromWatchlist(context.Context, string) (bool, error) {
	return f.removeWatched, nil
}

func (f *fakeStore) RemoveFromWatchlist(_ context.Context, _ string, mediaItemID string) (bool, error) {
	if f.failRemove[mediaItemID] {
		return false, errors.New("connection reset")
	}
	if !f.watchlist[mediaItemID] {
		return false, nil
	}
	delete(f.watchlist, mediaItemID)
	f.removed = append(f.removed, mediaItemID)
	return true, nil
}

type fakeItems map[string]*models.MediaItem

func (f fakeItems) GetByIDs(_ context.Context, ids []string) ([]*models.MediaItem, error) {
	var out []*models.MediaItem
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		if item, ok := f[id]; ok && !seen[id] {
			seen[id] = true
			out = append(out, item)
		}
	}
	return out, nil
}

type fakeDispatcher struct {
	events []watchsync.LocalListEvent
}

func (f *fakeDispatcher) HandleLocalListEvent(_ context.Context, event watchsync.LocalListEvent) error {
	f.events = append(f.events, event)
	return nil
}

// One movie's failed removal must not leave the batch's other watched movies
// on the watchlist: nothing reports them again once they are watched.
func TestProcessRemovesTheRestAfterAFailedRemoval(t *testing.T) {
	store := &fakeStore{
		removeWatched: true,
		watchlist:     map[string]bool{"movie-a": true, "movie-b": true},
		failRemove:    map[string]bool{"movie-a": true},
	}
	m := &Maintainer{
		storeFor: func(context.Context, int) (maintainerStore, error) { return store, nil },
		items: fakeItems{
			"movie-a": {ContentID: "movie-a", Type: mediaTypeMovie},
			"movie-b": {ContentID: "movie-b", Type: mediaTypeMovie},
		},
	}

	err := m.process(context.Background(), 1, "profile", []string{"movie-a", "movie-b"})

	if err == nil {
		t.Fatal("process error = nil, want the failed removal reported")
	}
	if !slices.Equal(store.removed, []string{"movie-b"}) {
		t.Fatalf("removed = %v, want [movie-b]", store.removed)
	}
}
