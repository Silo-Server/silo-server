package adminjob

import (
	"context"

	"github.com/Silo-Server/silo-server/internal/cache"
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
