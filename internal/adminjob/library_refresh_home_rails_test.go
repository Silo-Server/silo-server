package adminjob

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/cache"
	"github.com/Silo-Server/silo-server/internal/models"
)

type libraryRefreshFailingRefresher struct{ fail string }

func (r libraryRefreshFailingRefresher) RefreshItem(ctx context.Context, contentID string) error {
	return r.RefreshItemForLibrary(ctx, contentID, 0)
}

func (r libraryRefreshFailingRefresher) RefreshItemForLibrary(_ context.Context, contentID string, _ int) error {
	if contentID == r.fail {
		return errors.New("provider failed")
	}
	return nil
}

// A library refresh tells every API node which items it changed, so the home
// rails that list them are evicted rather than served with the old titles
// until they expire. One event names the whole batch, and it goes out before
// the library-wide notice that makes clients reload.
func TestLibraryRefreshPublishesChangedItemsForHomeRails(t *testing.T) {
	t.Parallel()

	eventBus := &libraryRefreshTestEventBus{}
	executor := &LibraryRefreshExecutor{
		eventBus: eventBus,
		itemLister: &libraryRefreshTestLister{items: []LibraryRefreshItem{
			{ContentID: "movie-tmdb-1", TmdbID: "1"},
			{ContentID: "movie-tmdb-2", TmdbID: "2"},
			{ContentID: "movie-tmdb-3", TmdbID: "3"},
		}},
		folderRepo: &itemRefreshTestFolderRepo{folder: &models.MediaFolder{ID: 9, Enabled: true}},
		refresher:  libraryRefreshFailingRefresher{fail: "movie-tmdb-3"},
	}
	if _, err := executor.Execute(t.Context(), LibraryRefreshRequest{LibraryID: 9, Mode: LibraryRefreshModeQuick}, nil); err != nil {
		t.Fatalf("Execute() error = %v", err)
	}

	var changed []string
	changedEvents := 0
	for _, event := range eventBus.events {
		switch event.Type {
		case cache.EventCatalogItemChanged:
			changedEvents++
			changed = append(changed, strings.Fields(event.Payload)...)
		case cache.EventMetadataUpdated:
			if changedEvents == 0 {
				t.Fatalf("events = %#v, want catalog_item_changed before metadata_updated", eventBus.events)
			}
		}
	}
	slices.Sort(changed)
	if changedEvents != 1 || !slices.Equal(changed, []string{"movie-tmdb-1", "movie-tmdb-2"}) {
		t.Fatalf("catalog_item_changed events = %d naming %v, want one naming movie-tmdb-1 and movie-tmdb-2", changedEvents, changed)
	}
}
