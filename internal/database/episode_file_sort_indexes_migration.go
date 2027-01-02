package database

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/pressly/goose/v3"
)

const (
	episodeSortKeysVersion    = 20261228094857
	episodeSortIndexesVersion = 20261229182459
)

// Build outside the backfill transaction so readers and file writers can
// resume, and keep completed indexes if startup was interrupted.
func episodeFileSortIndexesMigration() *goose.Migration {
	indexes := []struct {
		name, direct, serving string
		descending            bool
	}{
		{"idx_episode_catalog_entries_direct_resolution", "direct_resolution_rank", "max_resolution_rank", true},
		{"idx_episode_catalog_entries_direct_bitrate", "direct_bitrate", "max_bitrate", true},
		{"idx_episode_catalog_entries_direct_resolution_asc", "direct_resolution_rank", "max_resolution_rank", false},
		{"idx_episode_catalog_entries_direct_bitrate_asc", "direct_bitrate", "max_bitrate", false},
	}
	m := goose.NewGoMigration(
		episodeSortIndexesVersion,
		&goose.GoFunc{RunDB: func(ctx context.Context, db *sql.DB) error {
			return withConcurrentIndexConnection(ctx, db, func(conn *sql.Conn) error {
				for _, index := range indexes {
					build := fmt.Sprintf(`CREATE INDEX CONCURRENTLY %s ON public.episode_catalog_entries (
						media_folder_id,
						public.episode_catalog_file_order(CASE WHEN file_sort_override THEN %s ELSE %s END, %t),
						sort_key, episode_id
					)`, index.name, index.direct, index.serving, index.descending)
					if err := ensureIndexConcurrently(ctx, conn, "public."+index.name, build); err != nil {
						return err
					}
				}
				_, err := conn.ExecContext(ctx, "ANALYZE public.episode_catalog_entries")
				return err
			})
		}},
		&goose.GoFunc{RunDB: func(ctx context.Context, db *sql.DB) error {
			for _, index := range indexes {
				if _, err := db.ExecContext(ctx, "DROP INDEX CONCURRENTLY IF EXISTS public."+index.name); err != nil {
					return err
				}
			}
			return nil
		}},
	)
	m.Source = "20261229182459_episode_direct_file_sort_indexes.go"
	return m
}
