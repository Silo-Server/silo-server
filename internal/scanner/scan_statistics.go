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
	// In a smaller table a bad plan costs too little to matter.
	scanStatisticsMinBytes = 64 << 10
	scanStatisticsMinRows  = 200
	// The scan waits for its last refresh, so slow storage must not hold it up.
	scanStatisticsTimeout = 30 * time.Second
	// A table locked just after the check for locks still holds up reading its size.
	scanStatisticsReadTimeout = 5 * time.Second
)

// importTables are the tables scanning and matching fill and then look up or
// join for every file or title.
var importTables = []string{
	"media_files", "media_items", "media_item_libraries", "media_item_provider_ids",
	"movie_match_queue", "series_root_match_queue", "skipped_media_roots",
	"scanned_media_groups", "seasons", "episodes", "episode_libraries",
	"episode_catalog_entries", "people", "item_people", "metadata_refresh_debt",
}

// RefreshStatistics analyzes the tables that scanning and matching fill, while
// they fill them, until the returned stop is called. started reports whether the
// pass has found work, so that one without any runs no statement.
//
// Postgres records an index created on an empty table as holding no rows, and
// keeps planning that way until the table is analyzed. A first scan therefore
// ran with full index scans priced like primary key lookups: matching, which
// drains the same tables as the scan fills them, reread every scanned file for
// each queued one. Autovacuum corrects this only on its next pass, about a
// minute later.
func (r *FileRepository) RefreshStatistics(ctx context.Context, folderID int, started func() bool) (stop func()) {
	refresh := func() {
		if !started() || ctx.Err() != nil {
			return
		}
		refreshCtx, cancel := context.WithTimeout(ctx, scanStatisticsTimeout)
		defer cancel()
		if err := r.analyzeGrownTables(refreshCtx); err != nil && ctx.Err() == nil {
			slog.WarnContext(ctx, "scanner: refreshing planner statistics failed", "component", "scanner",
				"folder_id", folderID, "error", err)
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
				// Whatever follows plans with these numbers.
				refresh()
				return
			case <-ticker.C:
				refresh()
				// After a long refresh, a waiting stop goes before the next tick.
				ticker.Reset(scanStatisticsInterval)
			}
		}
	})
	return func() {
		close(stopCh)
		wg.Wait()
	}
}

// analyzeGrownTables analyzes the import tables that have doubled in size or in
// rows since Postgres last counted them, smallest first. An import of any size
// then analyzes each a handful of times, and adding a few files to a large
// library analyzes none.
//
// The size includes rows that sessions have yet to report, so the last burst of
// a pass counts. The rows cover space freed by updates, which an import can fill
// without the table growing. A table another session is vacuuming, analyzing or
// has locked exclusively is skipped.
func (r *FileRepository) analyzeGrownTables(ctx context.Context) error {
	readCtx, cancel := context.WithTimeout(ctx, scanStatisticsReadTimeout)
	defer cancel()
	var tables string
	if err := r.pool.QueryRow(readCtx, `
		SELECT coalesce(string_agg(name, ', ' ORDER BY size), '')
		FROM unnest($1::text[]) name
		JOIN pg_class ON oid = name::regclass
		CROSS JOIN LATERAL (
			-- Reading the size of a table waits for an exclusive lock on it.
			SELECT CASE WHEN oid NOT IN (
				SELECT relation FROM pg_locks
				WHERE locktype = 'relation' AND mode = 'AccessExclusiveLock'
					AND database = (SELECT oid FROM pg_database WHERE datname = current_database())
			) THEN pg_relation_size(oid) END AS size
		) AS unlocked
		WHERE size >= $2
			AND (size >= 2 * relpages::bigint * current_setting('block_size')::bigint
				OR pg_stat_get_live_tuples(oid) >= greatest(2 * reltuples, $3))
	`, importTables, scanStatisticsMinBytes, scanStatisticsMinRows).Scan(&tables); err != nil {
		return fmt.Errorf("reading the growth of import tables: %w", err)
	}
	if tables == "" {
		return nil
	}
	if _, err := r.pool.Exec(ctx, `ANALYZE (SKIP_LOCKED) `+tables); err != nil {
		return fmt.Errorf("analyzing import tables: %w", err)
	}
	return nil
}
