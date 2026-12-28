package database

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/pressly/goose/v3"
)

// A refresh can retry failed jobs and waits for running ones. It combines
// target and series matches before sorting by due time. Keeping next_attempt_at
// in this partial index can make the artwork backfill scan every parked
// failure to check a single slot. Global claims have their own due index.
//
// Keep the full series index. silo_rename_content_ids updates series_id
// across all statuses, including retained successes.
func imageCacheTargetIndexMigration() *goose.Migration {
	const (
		version int64 = 20261226044956
		full          = "metadata_image_cache_jobs_target_status_due_idx"
		active        = "metadata_image_cache_jobs_active_target_status_idx"
	)
	m := goose.NewGoMigration(
		version,
		&goose.GoFunc{RunDB: func(ctx context.Context, db *sql.DB) error {
			return replaceIndexConcurrently(ctx, db, "public."+active,
				"CREATE INDEX CONCURRENTLY "+active+" ON public.metadata_image_cache_jobs (target_content_id, status)"+
					" WHERE status IN ('queued', 'running', 'failed')",
				"public."+full)
		}},
		&goose.GoFunc{RunDB: func(ctx context.Context, db *sql.DB) error {
			return replaceIndexConcurrently(ctx, db, "public."+full,
				"CREATE INDEX CONCURRENTLY "+full+" ON public.metadata_image_cache_jobs (target_content_id, status, next_attempt_at, id)",
				"public."+active)
		}},
	)
	m.Source = fmt.Sprintf("%d_narrow_image_cache_target_index.go", version)
	return m
}
