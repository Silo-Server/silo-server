package scanner

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/database/pglock"
)

const (
	importStatisticsInterval = 2 * time.Second
	// Below this many files, or changed rows of a table, a bad plan costs too
	// little to matter.
	importStatisticsMin = 200
	// The import waits for its last refresh, so slow storage must not hold it up.
	importStatisticsTimeout = 30 * time.Second

	importStatisticsLock int64 = 0x53494C4F494D5053 // "SILOIMPS"
)

// importTables are the tables scanning and matching fill and then look up or
// join for every file or title.
var importTables = []string{
	"media_files", "media_items", "media_item_libraries", "media_item_provider_ids",
	"movie_match_queue", "series_root_match_queue", "skipped_media_roots",
	"scanned_media_groups", "seasons", "episodes", "episode_libraries",
	"episode_catalog_entries", "people", "metadata_refresh_debt",
}

// ImportStatistics analyzes the tables an import fills while it fills them.
//
// Postgres records an index created on an empty table as holding no rows, and
// keeps planning that way until the table is analyzed. A first scan therefore
// ran with full index scans priced like primary key lookups: matching reread
// every scanned file for each queued one, and the next scan every item for each
// file. Autovacuum corrects this only on its next pass, about a minute later.
//
// A table is analyzed once at least as many rows changed as Postgres last
// counted in it. An import of any size then analyzes each table a limited
// number of times, and adding a few titles to a large library analyzes nothing.
// Updates count too: matching fills in columns that were empty when the scan
// analyzed them. Postgres keeps the number of changes for all servers together,
// and one of them analyzes at a time.
type ImportStatistics struct {
	pool *pgxpool.Pool
	// files reports how many files the import has added or matched so far.
	files func() int64

	mu        sync.Mutex // held during a refresh
	checkedAt int64
	// failedAt has the changes of a table that could not be analyzed, or not in
	// time. It waits until they have doubled, so slow storage isn't read in vain
	// for every few files.
	failedAt map[string]int64
}

// NewImportStatistics returns the statistics refresh of an import that reports
// its progress through files.
func NewImportStatistics(pool *pgxpool.Pool, files func() int64) *ImportStatistics {
	return &ImportStatistics{pool: pool, files: files, failedAt: map[string]int64{}}
}

// Watch refreshes the statistics as the import grows, until the returned stop
// is called. Imports that run side by side can share one ImportStatistics.
func (s *ImportStatistics) Watch(ctx context.Context) (stop func()) {
	if s == nil || s.pool == nil {
		return func() {}
	}
	stopCh := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		ticker := time.NewTicker(importStatisticsInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-stopCh:
				// Whatever follows the import plans with these numbers.
				s.refresh(ctx, true)
				return
			case <-ticker.C:
				s.refresh(ctx, false)
				// After a long refresh a stop goes before the next tick.
				ticker.Reset(importStatisticsInterval)
			}
		}
	})
	return func() {
		close(stopCh)
		wg.Wait()
	}
}

// refresh analyzes what changed enough, once enough files were added since the
// last refresh of a pass. One during a pass misses rows that busy sessions have
// not reported yet, so it doesn't count.
func (s *ImportStatistics) refresh(ctx context.Context, last bool) {
	if last {
		s.mu.Lock()
	} else if !s.mu.TryLock() {
		return
	}
	defer s.mu.Unlock()
	files := s.files()
	if files-s.checkedAt < importStatisticsMin || ctx.Err() != nil {
		return
	}
	refreshCtx, cancel := context.WithTimeout(ctx, importStatisticsTimeout)
	defer cancel()
	if last {
		s.reportChanges(refreshCtx)
	}
	checked, err := s.analyzeChanged(refreshCtx)
	if ctx.Err() != nil {
		// Another pass can share s, so a canceled one leaves the check to it.
		return
	}
	if err != nil {
		slog.WarnContext(ctx, "scanner: refreshing planner statistics failed", "component", "scanner", "error", err)
	}
	if checked && last {
		s.checkedAt = files
	}
}

// reportChanges has the pool's idle sessions report the rows they changed. Each
// keeps its counts to itself for up to a second, or ten once it is idle.
func (s *ImportStatistics) reportChanges(ctx context.Context) {
	for _, conn := range s.pool.AcquireAllIdle(ctx) {
		_, _ = conn.Exec(ctx, `SELECT pg_stat_force_next_flush()`)
		conn.Release()
	}
}

// analyzeChanged analyzes the import tables that changed enough. It reports
// false when another server is doing that, when the changes or the lock could not
// be read, or when the time ran out before the last table.
func (s *ImportStatistics) analyzeChanged(ctx context.Context) (bool, error) {
	if tables, err := s.changedTables(ctx); err != nil || len(tables) == 0 {
		return err == nil, err
	}
	// Pages and matching need the pool's connections while the tables are read.
	lock, acquired, err := pglock.TryAcquireSession(ctx, s.pool, importStatisticsLock)
	if err != nil || !acquired {
		return false, err
	}
	defer lock.Release(ctx) //nolint:errcheck // Closing the session frees the lock.
	// Another server may have analyzed them since.
	tables, err := s.changedTables(ctx)
	if err != nil {
		return false, err
	}
	var failed error
	for _, table := range tables {
		if ctx.Err() != nil {
			return false, failed
		}
		// The lock ANALYZE takes stops no read or write, and a table another
		// session vacuums or analyzes is skipped.
		_, err := lock.Conn().Exec(ctx, `ANALYZE (SKIP_LOCKED) `+table.Name)
		if err == nil {
			delete(s.failedAt, table.Name)
			continue
		}
		failed = errors.Join(failed, fmt.Errorf("analyzing %s: %w", table.Name, err))
		if lock.Conn().IsClosed() && !errors.Is(ctx.Err(), context.DeadlineExceeded) {
			// A canceled pass or a lost session says nothing about the table.
			break
		}
		s.failedAt[table.Name] = table.Changes
	}
	return true, failed
}

type changedTable struct {
	Name    string
	Changes int64 // rows changed since the last ANALYZE
}

// changedTables lists the import tables to analyze, smallest first. It leaves
// out a table that the migration of a newer server removed.
func (s *ImportStatistics) changedTables(ctx context.Context) ([]changedTable, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT name, pg_stat_get_mod_since_analyze(oid)
		FROM unnest($1::text[]) name
		JOIN pg_class ON oid = to_regclass(name)
		WHERE pg_stat_get_mod_since_analyze(oid) >= GREATEST(reltuples, $2)
		ORDER BY relpages`, importTables, importStatisticsMin)
	if err != nil {
		return nil, fmt.Errorf("reading changes to import tables: %w", err)
	}
	tables, err := pgx.CollectRows(rows, pgx.RowToStructByPos[changedTable])
	if err != nil {
		return nil, fmt.Errorf("reading changes to import tables: %w", err)
	}
	return slices.DeleteFunc(tables, func(table changedTable) bool {
		failedAt := s.failedAt[table.Name]
		// Fewer changes than then mean that autovacuum analyzed it.
		return table.Changes >= failedAt && table.Changes < 2*failedAt
	}), nil
}
