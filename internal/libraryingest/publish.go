package libraryingest

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"

	"github.com/Silo-Server/silo-server/internal/cache"
	"github.com/Silo-Server/silo-server/internal/notifications"
	"github.com/Silo-Server/silo-server/internal/scanner"
)

// shouldPublish reports whether a scan changed the library, given the last item
// change from before it. Titles that stay without a match aren't a change: the
// event makes every server drop cached rows and recount, and clients fetch the
// library again.
func (e *Executor) shouldPublish(ctx context.Context, folderID int, changeBefore int64, result *Result) bool {
	if result.MatchedFiles > 0 || result.RetriedItems > 0 || result.LocalMetadataReapplied > 0 {
		return true
	}
	if result.ScanResult == nil {
		return true
	}
	if result.ScanResult.New > 0 ||
		result.ScanResult.Updated > 0 ||
		result.ScanResult.Missing > 0 ||
		result.ScanResult.FilesDeleted > 0 ||
		result.ScanResult.MembershipsRemoved > 0 ||
		result.ScanResult.ItemsDeleted > 0 {
		return true
	}
	if result.StillUnmatchedWarnings == 0 {
		return false
	}
	if !e.wasAnnounced(folderID) {
		return true
	}
	// Matching can add a title, or a show's episodes, without finding a match.
	// Nothing above counts that for files an earlier scan stored.
	change := e.lastItemChange(ctx, folderID)
	return change < 0 || change != changeBefore
}

func (e *Executor) wasAnnounced(folderID int) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.announced[folderID]
}

func (e *Executor) setAnnounced(folderID int, announced bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !announced {
		delete(e.announced, folderID)
		return
	}
	if e.announced == nil {
		e.announced = make(map[int]bool)
	}
	e.announced[folderID] = true
}

// lastItemChange returns a negative number if the last item change is unknown.
func (e *Executor) lastItemChange(ctx context.Context, folderID int) int64 {
	if e.folders == nil {
		return 0
	}
	change, err := e.folders.LastItemChange(ctx)
	if err != nil {
		slog.WarnContext(ctx, "library ingest: reading the last item change failed", "component", "libraryingest",
			"folder_id", folderID, "error", err)
		return -1
	}
	return change
}

func (e *Executor) publishChanges(ctx context.Context, folderID int, result *Result) error {
	scanResult := result.ScanResult
	if e.events != nil {
		if err := e.events.Publish(ctx, cache.ChannelCatalog, cache.Event{
			Type:    cache.EventScanComplete,
			Payload: strconv.Itoa(folderID),
		}); err != nil {
			return fmt.Errorf("publish scan complete: %w", err)
		}
	}
	if e.realtime != nil {
		if err := e.realtime.PublishCatalogLibraryChanged(ctx, notifications.LibraryChangeEvent{
			LibraryID:              folderID,
			Reason:                 "scan",
			New:                    scanResultCount(scanResult, func(value *scanner.ScanResult) int { return value.New }),
			Updated:                scanResultCount(scanResult, func(value *scanner.ScanResult) int { return value.Updated }),
			Missing:                scanResultCount(scanResult, func(value *scanner.ScanResult) int { return value.Missing }),
			MatchedFiles:           result.MatchedFiles,
			RetriedItems:           result.RetriedItems,
			StillUnmatchedWarnings: result.StillUnmatchedWarnings,
		}); err != nil {
			return fmt.Errorf("publish realtime library change: %w", err)
		}
	}

	return nil
}
