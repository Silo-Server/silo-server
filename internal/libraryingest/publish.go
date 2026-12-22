package libraryingest

import (
	"context"
	"fmt"
	"strconv"

	"github.com/Silo-Server/silo-server/internal/cache"
	"github.com/Silo-Server/silo-server/internal/notifications"
	"github.com/Silo-Server/silo-server/internal/scanner"
)

func shouldPublish(result *Result) bool {
	if result == nil {
		return false
	}
	if result.MatchedFiles > 0 || result.RetriedItems > 0 || result.StillUnmatchedWarnings > 0 || result.LocalMetadataReapplied > 0 {
		return true
	}
	if result.ScanResult == nil {
		return true
	}
	return result.ScanResult.New > 0 ||
		result.ScanResult.Updated > 0 ||
		result.ScanResult.Missing > 0 ||
		result.ScanResult.FilesDeleted > 0 ||
		result.ScanResult.MembershipsRemoved > 0 ||
		result.ScanResult.ItemsDeleted > 0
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
