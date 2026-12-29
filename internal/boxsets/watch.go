package boxsets

import (
	"context"
	"encoding/json"
	"log/slog"
	"slices"
	"strconv"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
	evt "github.com/Silo-Server/silo-server/internal/events"
	"github.com/Silo-Server/silo-server/internal/notifications"
)

// matchSettle is how long Watch waits after the last metadata change before
// starting a sync, so a scan that matches many movies starts one run.
const matchSettle = 20 * time.Second

// Libraries lists the libraries with box sets on. *catalog.BoxSetRepository
// satisfies it.
type Libraries interface {
	BoxSetLibraries(ctx context.Context) ([]catalog.BoxSetLibrary, error)
}

// Watch starts a sync shortly after this node changes catalog metadata in a
// library with box sets on, so a movie matched into it joins its box set
// without waiting for the periodic run. Only changes this node published
// count: every node sees every change, and one sync is enough. It returns when
// ctx ends.
func Watch(ctx context.Context, hub *evt.Hub, libraries Libraries, start func()) {
	if hub == nil || libraries == nil || start == nil {
		return
	}
	events, unsubscribe := hub.Subscribe()
	defer unsubscribe()
	var settle <-chan time.Time
	// changed holds the library IDs of the changes being settled.
	changed := make(map[string]struct{})
	for {
		select {
		case <-ctx.Done():
			return
		case env, ok := <-events:
			if !ok {
				return
			}
			if env.Channel == evt.ChannelCatalog && env.Event == string(notifications.TypeCatalogItemChanged) && env.SourceID == hub.SourceID() {
				var change notifications.CatalogItemChange
				_ = json.Unmarshal(env.Data, &change) // an unreadable change names no library
				changed[change.LibraryID] = struct{}{}
				settle = time.After(matchSettle)
			}
		case <-settle:
			settle = nil
			if concernsBoxSets(ctx, libraries, changed) {
				start()
			}
			clear(changed)
		}
	}
}

// concernsBoxSets reports whether any of the changed libraries has box sets
// on. A change that names no library may concern one, and so may every change
// while the libraries cannot be read.
func concernsBoxSets(ctx context.Context, libraries Libraries, changed map[string]struct{}) bool {
	if _, unnamed := changed[""]; unnamed {
		return true
	}
	enabled, err := libraries.BoxSetLibraries(ctx)
	if err != nil {
		slog.WarnContext(ctx, "box sets: listing box set libraries failed", "component", "boxsets", "error", err)
		return true
	}
	return slices.ContainsFunc(enabled, func(library catalog.BoxSetLibrary) bool {
		_, ok := changed[strconv.Itoa(library.ID)]
		return ok
	})
}
