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

type libraryRefreshCancelingRefresher struct {
	cancelOn string
	cancel   context.CancelFunc
}

func (r libraryRefreshCancelingRefresher) RefreshItem(ctx context.Context, contentID string) error {
	return r.RefreshItemForLibrary(ctx, contentID, 0)
}

func (r libraryRefreshCancelingRefresher) RefreshItemForLibrary(ctx context.Context, contentID string, _ int) error {
	if contentID == r.cancelOn {
		r.cancel()
		return ctx.Err()
	}
	return nil
}

// A refresh canceled partway has still committed the items it finished, so
// their rails are evicted and clients are told to reload, in that order.
func TestCanceledLibraryRefreshStillEvictsCommittedItems(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	eventBus := &libraryRefreshTestEventBus{}
	executor := &LibraryRefreshExecutor{
		eventBus: eventBus,
		itemLister: &libraryRefreshTestLister{items: []LibraryRefreshItem{
			{ContentID: "movie-tmdb-1", TmdbID: "1"},
			{ContentID: "movie-tmdb-2", TmdbID: "2"},
		}},
		folderRepo: &itemRefreshTestFolderRepo{folder: &models.MediaFolder{ID: 9, Enabled: true}},
		refresher:  libraryRefreshCancelingRefresher{cancelOn: "movie-tmdb-2", cancel: cancel},
	}
	// Execute returns nil instead when both results arrive before it sees
	// the cancel; the events must be the same either way.
	if _, err := executor.Execute(ctx, LibraryRefreshRequest{LibraryID: 9, Mode: LibraryRefreshModeQuick}, nil); err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("Execute() error = %v, want nil or context.Canceled", err)
	}

	var types []string
	for _, event := range eventBus.events {
		types = append(types, event.Type)
		if event.Type == cache.EventCatalogItemChanged && event.Payload != "movie-tmdb-1" {
			t.Fatalf("catalog_item_changed payload = %q, want movie-tmdb-1", event.Payload)
		}
	}
	if !slices.Equal(types, []string{cache.EventCatalogItemChanged, cache.EventMetadataUpdated}) {
		t.Fatalf("events = %v, want catalog_item_changed then metadata_updated", types)
	}
}
