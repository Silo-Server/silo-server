package adminjob

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/cache"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/notifications"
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

// A library refresh tells every API node which items it refreshed, so the home
// rails that list them are evicted rather than served with the old titles
// until they expire. A failed item counts too, since its refresh can have
// committed part of its changes. One event names the whole batch, and it goes
// out before the library-wide notice that makes clients reload.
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
	if changedEvents != 1 || !slices.Equal(changed, []string{"movie-tmdb-1", "movie-tmdb-2", "movie-tmdb-3"}) {
		t.Fatalf("catalog_item_changed events = %d naming %v, want one naming all three items", changedEvents, changed)
	}
}

// libraryRefreshCancelingFolderRepo cancels the job on its cancelOn-th lookup.
// The executor looks the library up once before the refresh and once before
// scheduling each item.
type libraryRefreshCancelingFolderRepo struct {
	itemRefreshTestFolderRepo
	cancelOn int
	cancel   context.CancelFunc
	calls    int
}

func (r *libraryRefreshCancelingFolderRepo) GetByID(ctx context.Context, id int) (*models.MediaFolder, error) {
	r.calls++
	if r.calls == r.cancelOn {
		r.cancel()
		return nil, ctx.Err()
	}
	return r.itemRefreshTestFolderRepo.GetByID(ctx, id)
}

// libraryRefreshLiveContextBus records only the events published with a
// context that is still live, as a Redis publish would.
type libraryRefreshLiveContextBus struct{ libraryRefreshTestEventBus }

func (b *libraryRefreshLiveContextBus) Publish(ctx context.Context, channel string, event cache.Event) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return b.libraryRefreshTestEventBus.Publish(ctx, channel, event)
}

// A refresh canceled partway has still committed the items it finished, so
// clients hear about each one, its rails are evicted, and then clients hear
// about the library, even though the job's context is gone.
func TestCanceledLibraryRefreshStillEvictsCommittedItems(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	eventBus := &libraryRefreshLiveContextBus{}
	executor := &LibraryRefreshExecutor{
		eventBus:    eventBus,
		realtimeHub: notifications.NewHub("test", eventBus),
		itemLister: &libraryRefreshTestLister{items: []LibraryRefreshItem{
			{ContentID: "movie-tmdb-1", TmdbID: "1"},
			{ContentID: "movie-tmdb-2", TmdbID: "2"},
		}},
		// The third lookup comes after movie-tmdb-1 is scheduled and before
		// movie-tmdb-2 is.
		folderRepo: &libraryRefreshCancelingFolderRepo{
			itemRefreshTestFolderRepo: itemRefreshTestFolderRepo{folder: &models.MediaFolder{ID: 9, Enabled: true}},
			cancelOn:                  3,
			cancel:                    cancel,
		},
		refresher: libraryRefreshFailingRefresher{},
	}
	if _, err := executor.Execute(ctx, LibraryRefreshRequest{LibraryID: 9, Mode: LibraryRefreshModeQuick}, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("Execute() error = %v, want context.Canceled", err)
	}

	var types []string
	for _, event := range eventBus.events {
		types = append(types, event.Type)
		if event.Type == cache.EventCatalogItemChanged && event.Payload != "movie-tmdb-1" {
			t.Fatalf("catalog_item_changed payload = %q, want movie-tmdb-1", event.Payload)
		}
	}
	// Each realtime notice, the item's and then the library's, reaches the
	// bus as a catalog_item_changed envelope followed by a metadata_updated
	// one.
	want := []string{
		cache.EventEventsNotification, cache.EventEventsNotification,
		cache.EventCatalogItemChanged,
		cache.EventMetadataUpdated,
		cache.EventEventsNotification, cache.EventEventsNotification,
	}
	if !slices.Equal(types, want) {
		t.Fatalf("events = %v, want %v", types, want)
	}
	if !strings.Contains(eventBus.events[0].Payload, "movie-tmdb-1") {
		t.Fatalf("item notice = %q, want one naming movie-tmdb-1", eventBus.events[0].Payload)
	}
}

type libraryRefreshTestLister struct{ items []LibraryRefreshItem }

func (l *libraryRefreshTestLister) ListLibraryItems(context.Context, int, LibraryRefreshMode) ([]LibraryRefreshItem, error) {
	return l.items, nil
}
