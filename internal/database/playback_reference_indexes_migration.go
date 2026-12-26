package database

import (
	"context"
	"database/sql"

	"github.com/pressly/goose/v3"
)

// Playback cleanup looks up a title across all profiles. A retry must keep
// any index that finished building and drop an invalid copy concurrently.
func playbackReferenceIndexesMigration() *goose.Migration {
	const history = "idx_user_watch_history_item"
	const progress = "idx_user_watch_progress_item"
	m := goose.NewGoMigration(
		20261226015737,
		&goose.GoFunc{RunDB: func(ctx context.Context, db *sql.DB) error {
			if err := ensureIndexConcurrently(ctx, db, "public."+history,
				"CREATE INDEX CONCURRENTLY "+history+" ON public.user_watch_history (media_item_id)"); err != nil {
				return err
			}
			return ensureIndexConcurrently(ctx, db, "public."+progress,
				"CREATE INDEX CONCURRENTLY "+progress+" ON public.user_watch_progress (media_item_id)")
		}},
		&goose.GoFunc{RunDB: func(ctx context.Context, db *sql.DB) error {
			if _, err := db.ExecContext(ctx, "DROP INDEX CONCURRENTLY IF EXISTS public."+progress); err != nil {
				return err
			}
			_, err := db.ExecContext(ctx, "DROP INDEX CONCURRENTLY IF EXISTS public."+history)
			return err
		}},
	)
	m.Source = "20261226015737_index_playback_references_by_item.go"
	return m
}
