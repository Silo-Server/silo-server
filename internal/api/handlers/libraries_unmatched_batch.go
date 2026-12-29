package handlers

import (
	"context"
	"log/slog"
	"net/http"
	"slices"

	"github.com/jackc/pgx/v5"
)

// MaxUnmatchedIgnoreBatchItems caps combined ignore + unignore IDs on
// PATCH /api/v2/libraries/unmatched-items/ignore.
const MaxUnmatchedIgnoreBatchItems = 100

// UnmatchedIgnoreBatchResult reports how many items transitioned in a batch.
type UnmatchedIgnoreBatchResult struct {
	Ignored   int
	Unignored int
	Unchanged int
}

// PatchUnmatchedItemsIgnored atomically marks ignoreIDs intentionally unmatched
// and clears the mark on unignoreIDs inside a single transaction, locking all
// target rows in sorted content_id order. Missing IDs in either direction fail
// atomically with 404; non-ignorable targets (matched items or books) in
// ignoreIDs fail atomically with 409 before any write. Matcher queues are
// refreshed after commit only for items whose state actually changed.
type unmatchedIgnoreRowState struct {
	isIgnored bool
	canIgnore bool
}

func lockUnmatchedIgnoreRows(ctx context.Context, tx pgx.Tx, sortedAll []string) (map[string]unmatchedIgnoreRowState, error) {
	const ignorable = `lower(trim(status)) IN ('pending', 'unmatched', 'ambiguous') AND type IN ('movie', 'series')`
	rows, err := tx.Query(ctx, `
		SELECT content_id, match_ignored_at IS NOT NULL, (`+ignorable+`)
		FROM media_items
		WHERE content_id = ANY($1::text[])
		ORDER BY content_id
		FOR UPDATE`, sortedAll)
	if err != nil {
		slog.ErrorContext(ctx, "locking media items for match ignore batch", "component", "api", "error", err)
		return nil, apiError(http.StatusInternalServerError, "internal_error", "Failed to update items")
	}
	states := make(map[string]unmatchedIgnoreRowState, len(sortedAll))
	for rows.Next() {
		var id string
		var st unmatchedIgnoreRowState
		if err := rows.Scan(&id, &st.isIgnored, &st.canIgnore); err != nil {
			rows.Close()
			return nil, apiError(http.StatusInternalServerError, "internal_error", "Failed to update items")
		}
		states[id] = st
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, apiError(http.StatusInternalServerError, "internal_error", "Failed to update items")
	}
	return states, nil
}

func classifyUnmatchedIgnoreDelta(
	states map[string]unmatchedIgnoreRowState,
	ignoreIDs, unignoreIDs []string,
) (toIgnore, toUnignore []string, unchanged int, err error) {
	for _, id := range ignoreIDs {
		st, ok := states[id]
		if !ok {
			return nil, nil, 0, apiError(http.StatusNotFound, "not_found", "Item not found")
		}
		if !st.canIgnore {
			return nil, nil, 0, apiError(http.StatusConflict, "conflict", "Only an unmatched movie or series can be ignored")
		}
		if st.isIgnored {
			unchanged++
			continue
		}
		toIgnore = append(toIgnore, id)
	}
	for _, id := range unignoreIDs {
		st, ok := states[id]
		if !ok {
			return nil, nil, 0, apiError(http.StatusNotFound, "not_found", "Item not found")
		}
		if !st.isIgnored {
			unchanged++
			continue
		}
		toUnignore = append(toUnignore, id)
	}
	return toIgnore, toUnignore, unchanged, nil
}

func (h *LibraryHandler) PatchUnmatchedItemsIgnored(
	ctx context.Context,
	ignoreIDs, unignoreIDs []string,
) (UnmatchedIgnoreBatchResult, error) {
	if h.pool == nil {
		return UnmatchedIgnoreBatchResult{}, apiError(http.StatusInternalServerError, "internal_error", "Database not configured")
	}

	allIDs := make([]string, 0, len(ignoreIDs)+len(unignoreIDs))
	allIDs = append(allIDs, ignoreIDs...)
	allIDs = append(allIDs, unignoreIDs...)
	if len(allIDs) == 0 {
		return UnmatchedIgnoreBatchResult{}, nil
	}
	sortedAll := slices.Clone(allIDs)
	slices.Sort(sortedAll)

	tx, err := h.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return UnmatchedIgnoreBatchResult{}, apiError(http.StatusInternalServerError, "internal_error", "Failed to update items")
	}
	defer func() { _ = tx.Rollback(ctx) }()

	states, err := lockUnmatchedIgnoreRows(ctx, tx, sortedAll)
	if err != nil {
		return UnmatchedIgnoreBatchResult{}, err
	}
	toIgnore, toUnignore, unchanged, err := classifyUnmatchedIgnoreDelta(states, ignoreIDs, unignoreIDs)
	if err != nil {
		return UnmatchedIgnoreBatchResult{}, err
	}

	if len(toIgnore) > 0 {
		if _, err := tx.Exec(ctx, `UPDATE media_items SET match_ignored_at = NOW() WHERE content_id = ANY($1::text[])`, toIgnore); err != nil {
			slog.ErrorContext(ctx, "setting media items match ignore batch", "component", "api", "error", err)
			return UnmatchedIgnoreBatchResult{}, apiError(http.StatusInternalServerError, "internal_error", "Failed to update items")
		}
	}
	if len(toUnignore) > 0 {
		if _, err := tx.Exec(ctx, `UPDATE media_items SET match_ignored_at = NULL WHERE content_id = ANY($1::text[])`, toUnignore); err != nil {
			slog.ErrorContext(ctx, "clearing media items match ignore batch", "component", "api", "error", err)
			return UnmatchedIgnoreBatchResult{}, apiError(http.StatusInternalServerError, "internal_error", "Failed to update items")
		}
	}

	if err := tx.Commit(ctx); err != nil {
		slog.ErrorContext(ctx, "committing match ignore batch", "component", "api", "error", err)
		return UnmatchedIgnoreBatchResult{}, apiError(http.StatusInternalServerError, "internal_error", "Failed to update items")
	}

	if len(toIgnore) > 0 {
		h.requeueItemsMatchWork(ctx, toIgnore, false)
	}
	if len(toUnignore) > 0 {
		h.requeueItemsMatchWork(ctx, toUnignore, true)
	}

	return UnmatchedIgnoreBatchResult{
		Ignored:   len(toIgnore),
		Unignored: len(toUnignore),
		Unchanged: unchanged,
	}, nil
}

type requeueSeriesRoot struct {
	folderID int
	path     string
}

type movieMatchQueueBatchEnqueuer interface {
	EnqueueMovieFiles(ctx context.Context, fileIDs []int) error
}

func (h *LibraryHandler) requeueItemsMatchWork(ctx context.Context, contentIDs []string, restored bool) {
	if len(contentIDs) == 0 || (h.MovieMatchQueueRepo == nil && h.SeriesMatchQueueRepo == nil) {
		return
	}
	rows, err := h.pool.Query(ctx, `
		SELECT mf.id, mf.media_folder_id, mf.observed_root_path,
		       CASE
				WHEN lower(trim(folders.type)) IN ('movie', 'movies') THEN 'movie'
				WHEN lower(trim(folders.type)) IN ('series', 'tv', 'show', 'tvshows') THEN 'series'
				WHEN lower(trim(folders.type)) = 'mixed' THEN lower(trim(mf.base_type))
				ELSE ''
		       END
		FROM media_files mf
		JOIN media_folders folders ON folders.id = mf.media_folder_id
		WHERE mf.content_id = ANY($1::text[]) AND mf.missing_since IS NULL
		ORDER BY mf.id
	`, contentIDs)
	if err != nil {
		slog.WarnContext(ctx, "listing batch item files to requeue match work", "component", "api", "count", len(contentIDs), "error", err)
		return
	}
	var movieFiles []int
	var roots []requeueSeriesRoot
	seen := map[requeueSeriesRoot]bool{}
	for rows.Next() {
		var fileID int
		var root requeueSeriesRoot
		var queueKind string
		if err := rows.Scan(&fileID, &root.folderID, &root.path, &queueKind); err != nil {
			rows.Close()
			slog.WarnContext(ctx, "scanning batch item file to requeue match work", "component", "api", "error", err)
			return
		}
		switch queueKind {
		case itemTypeMovie:
			movieFiles = append(movieFiles, fileID)
		case itemTypeSeries:
			if root.path != "" && !seen[root] {
				seen[root] = true
				roots = append(roots, root)
			}
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		slog.WarnContext(ctx, "iterating batch item files to requeue match work", "component", "api", "error", err)
		return
	}
	h.enqueueRequeuedMovieFiles(ctx, movieFiles)
	h.enqueueRequeuedSeriesRoots(ctx, roots, restored)
}

func (h *LibraryHandler) enqueueRequeuedMovieFiles(ctx context.Context, movieFiles []int) {
	if h.MovieMatchQueueRepo == nil || len(movieFiles) == 0 {
		return
	}
	if batch, ok := h.MovieMatchQueueRepo.(movieMatchQueueBatchEnqueuer); ok {
		if err := batch.EnqueueMovieFiles(ctx, movieFiles); err != nil {
			slog.WarnContext(ctx, "requeueing movie match work batch", "component", "api", "count", len(movieFiles), "error", err)
		}
		return
	}
	for _, fileID := range movieFiles {
		if err := h.MovieMatchQueueRepo.EnqueueMovieFile(ctx, fileID); err != nil {
			slog.WarnContext(ctx, "requeueing movie match work", "component", "api", "file_id", fileID, "error", err)
		}
	}
}

func (h *LibraryHandler) enqueueRequeuedSeriesRoots(ctx context.Context, roots []requeueSeriesRoot, restored bool) {
	if h.SeriesMatchQueueRepo == nil || len(roots) == 0 {
		return
	}
	for _, root := range roots {
		if err := h.SeriesMatchQueueRepo.EnqueueSeriesRoot(ctx, root.folderID, root.path); err != nil {
			slog.WarnContext(ctx, "requeueing series match work", "component", "api", "library_id", root.folderID, "error", err)
			continue
		}
		if restored {
			if err := h.SeriesMatchQueueRepo.WakeRoot(ctx, root.folderID, root.path); err != nil {
				slog.WarnContext(ctx, "waking series match work", "component", "api", "library_id", root.folderID, "error", err)
			}
		}
	}
}
