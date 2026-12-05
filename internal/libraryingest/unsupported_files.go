package libraryingest

import (
	"context"
	"log/slog"
	"slices"
	"time"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/scanner"
)

// UnsupportedFileRepository keeps the files scans skipped because of their
// type, for admins.
type UnsupportedFileRepository interface {
	Replace(ctx context.Context, folderID int, scopes []string, protectedPaths []string, unreadableEntries []string, startedAt time.Time, groups []models.UnsupportedMediaFileGroup) error
	AddNew(ctx context.Context, folderID int, startedAt time.Time, groups []models.UnsupportedMediaFileGroup) error
}

// SetUnsupportedFileRepository wires the list of files scans skip because of
// their type. Optional; without it the list is not kept.
func (e *Executor) SetUnsupportedFileRepository(repo UnsupportedFileRepository) {
	if e != nil {
		e.unsupported = repo
	}
}

// recordUnsupportedFiles keeps the list of files the scan skipped because of
// their type. A library scan replaces the library's list and a subtree scan
// the part under its subtree. Rows the scanner protected (an unreachable or
// suspect-empty root, a path it could not read) stay, as do rows a concurrent
// scan refreshed after this one started. A scan stopped by the empty-root
// guard or a total root outage skipped cleanup, so it only adds groups not
// stored yet: when a library's files were all replaced by unsupported ones,
// those are why it looks empty. A file scan, which walks nothing, leaves the
// list alone. The list is diagnostic, so a failure to write it is logged
// instead of failing the scan.
func (e *Executor) recordUnsupportedFiles(ctx context.Context, folder *models.MediaFolder, mode scopeMode, scopePath string, startedAt time.Time, scanResult *scanner.ScanResult) {
	if e.unsupported == nil || scanResult == nil || folder == nil {
		return
	}
	var scopes []string
	switch mode {
	case scopeModeLibrary:
		// No scopes: the whole library.
	case scopeModeSubtree:
		scopes = []string{scopePath}
	default:
		return
	}
	groups := scanner.GroupUnsupportedFiles(folder.ID, scanResult.UnsupportedFiles)
	allRootsUnreachable := mode == scopeModeLibrary &&
		len(scanResult.UnreachableRoots) > 0 &&
		len(onlineScopes(cleanRoots(folder.Paths), scanResult)) == 0
	var err error
	if scanResult.EmptyRootGuarded || allRootsUnreachable {
		err = e.unsupported.AddNew(ctx, folder.ID, startedAt, groups)
	} else {
		protected := slices.Concat(scanResult.ProtectedPaths, scanResult.IgnoredRoots)
		err = e.unsupported.Replace(ctx, folder.ID, scopes, protected, scanResult.UnreadableEntries, startedAt, groups)
	}
	if err != nil {
		slog.WarnContext(ctx, "library ingest: recording unsupported files failed", "component", "libraryingest",
			"folder_id", folder.ID,
			"mode", mode,
			"error", err,
		)
	}
}
