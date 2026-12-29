package scanner

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"
)

const (
	scanStatisticsInterval = 2 * time.Second
	// Below this many new files a bad plan costs too little to matter.
	defaultScanStatisticsMinFiles = 200
	// The scan waits for its last refresh, so slow storage must not hold it up.
	scanStatisticsTimeout = 30 * time.Second
)

// refreshImportStatistics analyzes the tables a large import fills, while it
// fills them, until the returned stop is called.
//
// Postgres records an index created on an empty table as holding no rows, and
// keeps planning that way until the table is analyzed. A first scan therefore
// ran with full index scans priced like primary key lookups: matching, which
// drains the same tables as the scan fills them, reread every scanned file for
// each queued one. Autovacuum corrects this only on its next pass, about a
// minute later.
func (s *Scanner) refreshImportStatistics(ctx context.Context, run *scopeRun) (stop func()) {
	minFiles := int64(cmp.Or(s.statisticsMinFiles, defaultScanStatisticsMinFiles))
	var analyzedAt int64
	refresh := func() {
		added := run.newCount.Load()
		if added-analyzedAt < minFiles || ctx.Err() != nil {
			return
		}
		refreshCtx, cancel := context.WithTimeout(ctx, scanStatisticsTimeout)
		defer cancel()
		analyzed, err := s.fileRepo.analyzeAfterGrowth(refreshCtx, added-analyzedAt)
		if err != nil {
			if ctx.Err() == nil {
				slog.WarnContext(ctx, "scanner: refreshing planner statistics failed", "component", "scanner",
					"folder_id", run.folder.ID, "error", err)
			}
			return
		}
		if analyzed {
			analyzedAt = added
		}
	}

	stopCh := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		ticker := time.NewTicker(scanStatisticsInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-stopCh:
				// Matching usually has a backlog left when the scan ends.
				refresh()
				return
			case <-ticker.C:
				refresh()
			}
		}
	})
	return func() {
		close(stopCh)
		wg.Wait()
	}
}

// analyzeAfterGrowth analyzes the tables scanning and matching fill once added
// files at least match what Postgres last counted in media_files. An import of
// any size then analyzes a handful of times, and adding to a library that is
// already large analyzes nothing. A table another session is vacuuming or
// analyzing is skipped.
func (r *FileRepository) analyzeAfterGrowth(ctx context.Context, added int64) (bool, error) {
	var grown bool
	if err := r.pool.QueryRow(ctx, `
		SELECT $1::float8 >= reltuples FROM pg_class WHERE oid = 'media_files'::regclass
	`, added).Scan(&grown); err != nil {
		return false, fmt.Errorf("reading media file row estimate: %w", err)
	}
	if !grown {
		return false, nil
	}
	if _, err := r.pool.Exec(ctx, `
		ANALYZE (SKIP_LOCKED) media_files, media_items, media_item_libraries,
			media_item_provider_ids, movie_match_queue, series_root_match_queue,
			skipped_media_roots, scanned_media_groups, seasons, episodes,
			episode_libraries, metadata_refresh_debt, book_editions
	`); err != nil {
		return false, fmt.Errorf("analyzing import tables: %w", err)
	}
	return true, nil
}
