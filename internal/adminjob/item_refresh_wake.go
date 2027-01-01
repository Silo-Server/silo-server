package adminjob

import (
	"context"
	"log/slog"
)

// itemRefreshSeriesRootWaker makes a scope's backed-off series roots due, and
// queues a root whose episodes lost their links.
type itemRefreshSeriesRootWaker interface {
	WakeInScope(ctx context.Context, folderID int, scopePath string) error
	EnqueueSeriesRoot(ctx context.Context, folderID int, observedRootPath string) error
}

// SetSeriesRootWaker lets a complete refresh match a series root that an
// earlier failure backed off in the TV match queue.
func (e *ItemRefreshExecutor) SetSeriesRootWaker(waker itemRefreshSeriesRootWaker) {
	e.seriesRoots = waker
}

// wakeSeriesRoots makes the refresh's own scan match its series roots. The
// files of a backed-off root would otherwise stay unlinked, missing from both
// the show and Unmatched Items, until its back-off ended or an admin retried
// it (#5337).
//
// Call it after the scope's links are cleared: a worker that claimed the root
// while its files were still linked could back it off again. A failed wake
// doesn't stop the refresh, whose scan must still relink what it can.
func (e *ItemRefreshExecutor) wakeSeriesRoots(ctx context.Context, req ItemRefreshRequest) {
	if !isSeriesTarget(req.RequestedType) || e.seriesRoots == nil {
		return
	}
	if err := e.seriesRoots.WakeInScope(ctx, req.ScanFolderID, req.ScanPath); err != nil {
		slog.WarnContext(ctx, "item refresh: could not wake the scope's series roots",
			"component", "adminjob",
			"folder_id", req.ScanFolderID,
			"scope", req.ScanPath,
			"error", err,
		)
	}
}

// releaseEpisodes hands the episodes that an older server put on a film back to
// their show. That show often has no item an admin could refresh, and matching
// never looks at a linked file again. If queueing fails, the next library scan
// queues the unlinked files.
func (e *ItemRefreshExecutor) releaseEpisodes(ctx context.Context, req ItemRefreshRequest) error {
	root, err := e.fileRepo.ReleaseEpisodesOfFilm(ctx, req.ScanFolderID, req.ScanPath, req.RequestedContentID)
	if err != nil || root == "" || e.seriesRoots == nil {
		return err
	}
	if err := e.seriesRoots.EnqueueSeriesRoot(ctx, req.ScanFolderID, root); err != nil {
		slog.WarnContext(ctx, "item refresh: could not queue the show of a film's folder",
			"component", "adminjob",
			"folder_id", req.ScanFolderID,
			"root", root,
			"error", err,
		)
	}
	return nil
}
