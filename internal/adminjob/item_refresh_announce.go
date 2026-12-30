package adminjob

import (
	"context"
	"slices"

	"github.com/Silo-Server/silo-server/internal/cache"
	"github.com/Silo-Server/silo-server/internal/metadata"
	"github.com/Silo-Server/silo-server/internal/notifications"
	"github.com/Silo-Server/silo-server/internal/scanner"
)

// movedContentIDs returns the given items that moved, each followed by the ID
// it lives under now.
func movedContentIDs(moves *metadata.ContentMoves, contentIDs ...string) []string {
	var moved []string
	for _, contentID := range contentIDs {
		if current := moves.Current(contentID); current != contentID {
			moved = append(moved, contentID, current)
		}
	}
	return moved
}

// announceItemChanged drops the cached home rails that list the item and tells
// open clients about it. A rail can list only the item this one was merged
// into, so moved names a moved item (or the moved series of a season or
// episode) under both IDs.
func (e *ItemRefreshExecutor) announceItemChanged(ctx context.Context, req ItemRefreshRequest, refreshContentID string, moved []string, scanResult *scanner.ScanResult, matched int) {
	// scan_complete only rotates Recently Added. Every other cached home rail
	// that lists the item would keep its pre-refresh values, for example the
	// manual edits a Reset to Provider just replaced. Evict this node's rails
	// directly as well: without Redis the bus is a no-op, and a failed publish
	// must not leave the node that ran the refresh serving stale rails.
	changed := distinctIDs(append([]string{refreshContentID, req.RequestedContentID}, moved...))
	if e.evictRails != nil {
		e.evictRails(changed...)
	}
	for _, contentID := range changed {
		e.publish(cache.EventCatalogItemChanged, contentID)
	}
	if e.realtimeHub != nil {
		if scanResult != nil && (scanResult.New > 0 || scanResult.Updated > 0 || scanResult.Missing > 0 || matched > 0) {
			_ = e.realtimeHub.PublishCatalogLibraryChanged(ctx, notifications.LibraryChangeEvent{
				LibraryID:    req.ScanFolderID,
				Reason:       "item_refresh",
				New:          scanResult.New,
				Updated:      scanResult.Updated,
				Missing:      scanResult.Missing,
				MatchedFiles: matched,
			})
		}
		// This event names the refreshed item, not the season or episode that
		// the refresh was requested for.
		for _, contentID := range distinctIDs(append([]string{refreshContentID}, moved...)) {
			_ = e.realtimeHub.PublishCatalogItemChanged(ctx, notifications.MetadataUpdateEvent{
				LibraryID: req.ScanFolderID,
				ContentID: contentID,
				Change:    metadataUpdatedChange,
			})
		}
	}
}

// distinctIDs returns the non-empty IDs in order, each once.
func distinctIDs(ids []string) []string {
	var out []string
	for _, id := range ids {
		if id != "" && !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	return out
}
