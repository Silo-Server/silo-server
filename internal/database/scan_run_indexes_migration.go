package database

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/pressly/goose/v3"
)

// The queue filters by mode when one worker pool is full and by folder on
// cancellation. Keep the key order for active runs, including paths for
// requests in the same batch. This also keeps the old index's size limit on
// paths at admission so a rollback can rebuild it. Finished runs need no
// second copy of the path. Event lookups and ON DELETE SET NULL only visit
// runs linked to an event.
func scanRunIndexesMigration() *goose.Migration {
	const (
		lookup = "idx_scan_runs_active_lookup"
		queue  = "idx_scan_runs_queue_order"
		event  = "idx_scan_runs_autoscan_event"
		linked = "idx_scan_runs_linked_autoscan_event"
	)
	m := goose.NewGoMigration(
		20261226044410,
		&goose.GoFunc{RunDB: func(ctx context.Context, db *sql.DB) error {
			if err := replaceIndexConcurrently(ctx, db, "public."+queue,
				"CREATE INDEX CONCURRENTLY "+queue+` ON public.scan_runs
					(status, requested_at, media_folder_id, mode,
					 (CASE WHEN status IN ('accepted', 'running') THEN path ELSE '' END))`,
				"public."+lookup); err != nil {
				return err
			}
			return replaceIndexConcurrently(ctx, db, "public."+linked,
				"CREATE INDEX CONCURRENTLY "+linked+" ON public.scan_runs (autoscan_event_id) WHERE autoscan_event_id IS NOT NULL",
				"public."+event)
		}},
		&goose.GoFunc{RunDB: func(ctx context.Context, db *sql.DB) error {
			if err := replaceIndexConcurrently(ctx, db, "public."+lookup,
				"CREATE INDEX CONCURRENTLY "+lookup+" ON public.scan_runs (status, requested_at, media_folder_id, mode, path)",
				"public."+queue); err != nil {
				return err
			}
			return replaceIndexConcurrently(ctx, db, "public."+event,
				"CREATE INDEX CONCURRENTLY "+event+" ON public.scan_runs (autoscan_event_id)",
				"public."+linked)
		}},
	)
	m.Source = fmt.Sprintf("%d_trim_scan_run_indexes.go", m.Version)
	return m
}
