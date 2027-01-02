package database

import (
	"context"
	"database/sql"

	"github.com/pressly/goose/v3"
)

const movieMarkerScanIndexVersion = 20261230120027

func movieMarkerScanIndexMigration() *goose.Migration {
	const index = "public.idx_media_files_movie_marker_scan_order"
	m := goose.NewGoMigration(
		movieMarkerScanIndexVersion,
		&goose.GoFunc{RunDB: func(ctx context.Context, db *sql.DB) error {
			return withConcurrentIndexConnection(ctx, db, func(conn *sql.Conn) error {
				return ensureIndexConcurrently(ctx, conn, index, `
					CREATE INDEX CONCURRENTLY idx_media_files_movie_marker_scan_order
					ON public.media_files (created_at DESC, id DESC)
					WHERE episode_id IS NULL AND missing_since IS NULL
					  AND COALESCE(extra_id, '') = '' AND COALESCE(presentation_part_total, 1) <= 1
				`)
			})
		}},
		&goose.GoFunc{RunDB: func(ctx context.Context, db *sql.DB) error {
			_, err := db.ExecContext(ctx, "DROP INDEX CONCURRENTLY IF EXISTS "+index)
			return err
		}},
	)
	m.Source = "20261230120027_index_movie_marker_scan_order.go"
	return m
}
