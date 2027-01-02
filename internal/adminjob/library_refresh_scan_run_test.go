package adminjob

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/cache"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/notifications"
)

type libraryRefreshTestEventBus struct {
	events []cache.Event
}

func (b *libraryRefreshTestEventBus) Publish(_ context.Context, _ string, event cache.Event) error {
	b.events = append(b.events, event)
	return nil
}

func (*libraryRefreshTestEventBus) Subscribe(context.Context, string, cache.EventHandler) error {
	return nil
}
func (*libraryRefreshTestEventBus) Close() error { return nil }

// liveContextEventBus drops events published on an ended context, as Redis
// does.
type liveContextEventBus struct{ libraryRefreshTestEventBus }

func (b *liveContextEventBus) Publish(ctx context.Context, channel string, event cache.Event) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return b.libraryRefreshTestEventBus.Publish(ctx, channel, event)
}

type oneMovieLister struct{}

func (oneMovieLister) ListLibraryItems(context.Context, int, LibraryRefreshMode) ([]LibraryRefreshItem, error) {
	return []LibraryRefreshItem{{ContentID: "movie-tmdb-1", TmdbID: "1"}}, nil
}

// cancelingRefresher commits its item just as the job is canceled.
type cancelingRefresher struct{ cancel context.CancelFunc }

func (r cancelingRefresher) RefreshItemForLibrary(context.Context, string, int) error {
	r.cancel()
	return nil
}

// A library refresh canceled partway keeps the items it committed, so it still
// tells every API node to drop its cached home rails, and only then tells
// clients, which reload Home.
func TestCanceledLibraryRefreshDropsCachedRails(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	bus := &liveContextEventBus{}
	executor := &LibraryRefreshExecutor{
		eventBus:    bus,
		realtimeHub: notifications.NewHub("test", bus),
		itemLister:  oneMovieLister{},
		folderRepo:  &itemRefreshTestFolderRepo{folder: &models.MediaFolder{ID: 9, Enabled: true}},
		refresher:   cancelingRefresher{cancel: cancel},
	}
	// The job's last item may finish before the cancel is noticed.
	if _, err := executor.Execute(ctx, LibraryRefreshRequest{LibraryID: 9}, nil); err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("Execute() error = %v, want none or context.Canceled", err)
	}

	var got []string
	for _, event := range bus.events {
		got = append(got, event.Type)
	}
	// Clients get the library notice as two envelopes.
	want := []string{cache.EventMetadataUpdated, cache.EventEventsNotification, cache.EventEventsNotification}
	if !slices.Equal(got, want) {
		t.Fatalf("events after a cancel = %v, want %v", got, want)
	}
}
