package database

import (
	"context"
	"database/sql"

	"github.com/pressly/goose/v3"
)

// Order the unanchored index by episode ID, so a query can seek the first and
// last ID of a local series, and include every local episode, even one whose
// ID happens to match the provider pattern. The new predicate contains the old
// one, so queries written for the old index, a previous server's included, use
// this one.
//
// A Go migration so that a retried run keeps the index it built: the table
// always has one of the two.
func unanchoredEpisodeIndexMigration() *goose.Migration {
	const (
		ordered  = "idx_episodes_series_unanchored_id"
		original = "idx_episodes_series_unanchored"
	)
	m := goose.NewGoMigration(
		20261229193145,
		&goose.GoFunc{RunDB: func(ctx context.Context, db *sql.DB) error {
			return replaceIndexConcurrently(ctx, db, "public."+ordered,
				"CREATE INDEX CONCURRENTLY "+ordered+` ON public.episodes (series_id, content_id)
				WHERE NOT starts_with(series_id, 'series-')
				   OR NOT starts_with(content_id, 'episode-' || substr(series_id, 8) || '-')`,
				"public."+original)
		}},
		&goose.GoFunc{RunDB: func(ctx context.Context, db *sql.DB) error {
			return replaceIndexConcurrently(ctx, db, "public."+original,
				"CREATE INDEX CONCURRENTLY "+original+` ON public.episodes (series_id) INCLUDE (content_id)
				WHERE NOT starts_with(content_id, 'episode-' || substr(series_id, 8) || '-')`,
				"public."+ordered)
		}},
	)
	m.Source = "20261229193145_order_unanchored_episode_ids.go"
	return m
}
