package scanner

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"
)

const (
	scanStatisticsInterval = 2 * time.Second
	// Below this many new files a bad plan costs too little to matter.
	scanStatisticsMinFiles = 200
	// The scan waits for its last refresh, so slow storage must not hold it up.
	scanStatisticsTimeout = 30 * time.Second
)

// RefreshStatistics analyzes the tables a large import fills, while it fills
// them, until the returned stop is called: each time the number of files it has
// added or matched, which files reports, has doubled, and at the end.
//
// Postgres records an index created on an empty table as holding no rows, and
// keeps planning that way until the table is analyzed. A first scan therefore
// ran with full index scans priced like primary key lookups: matching, which
// drains the same tables as the scan fills them, reread every scanned file for
// each queued one. Autovacuum corrects this only on its next pass, about a
// minute later.
func (r *FileRepository) RefreshStatistics(ctx context.Context, folderID int, files func() int64) (stop func()) {
	var analyzedAt int64
	refresh := func(minFiles int64) {
		added := files()
		if added-analyzedAt < minFiles || ctx.Err() != nil {
			return
		}
		refreshCtx, cancel := context.WithTimeout(ctx, scanStatisticsTimeout)
		defer cancel()
		if err := r.analyzeSmallTables(refreshCtx, added); err != nil {
			if ctx.Err() == nil {
				slog.WarnContext(ctx, "scanner: refreshing planner statistics failed", "component", "scanner",
					"folder_id", folderID, "error", err)
			}
			return
		}
		analyzedAt = added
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
				// Whatever follows plans with these numbers.
				refresh(scanStatisticsMinFiles)
				return
			case <-ticker.C:
				refresh(max(scanStatisticsMinFiles, analyzedAt))
			}
		}
	})
	return func() {
		close(stopCh)
		wg.Wait()
	}
}

// importTables are the tables scanning and matching fill and then look up or
// join for every file or title.
var importTables = []string{
	"media_files", "media_items", "media_item_libraries", "media_item_provider_ids",
	"movie_match_queue", "series_root_match_queue", "skipped_media_roots",
	"scanned_media_groups", "seasons", "episodes", "episode_libraries",
	"episode_catalog_entries", "people", "metadata_refresh_debt",
}

// analyzeSmallTables analyzes the import tables whose row estimate is no higher
// than the number of files the import has handled. Once Postgres has seen rows in
// a table, it scales their number as the table grows, so the tables of a large
// library are left to autovacuum. A table that another session is vacuuming or
// analyzing is skipped.
func (r *FileRepository) analyzeSmallTables(ctx context.Context, files int64) error {
	var tables string
	if err := r.pool.QueryRow(ctx, `
		SELECT coalesce(string_agg(name, ', ' ORDER BY relpages), '')
		FROM unnest($1::text[]) name
		JOIN pg_class ON oid = to_regclass(name)
		WHERE reltuples <= $2::float8
	`, importTables, files).Scan(&tables); err != nil {
		return fmt.Errorf("reading row estimates of import tables: %w", err)
	}
	if tables == "" {
		return nil
	}
	if _, err := r.pool.Exec(ctx, `ANALYZE (SKIP_LOCKED) `+tables); err != nil {
		return fmt.Errorf("analyzing import tables: %w", err)
	}
	return nil
}
