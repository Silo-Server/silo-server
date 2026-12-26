package database

import (
	"context"
	"database/sql"

	"github.com/pressly/goose/v3"
)

// The calendar needs the date range. Upcoming episodes break date ties by
// title before content_id, so the index couldn't supply their full order.
// With just the date, PostgreSQL can store a day's key once for many episodes.
func episodeAirDateIndexMigration() *goose.Migration {
	const (
		day    = "idx_episodes_release_day"
		oldDay = "idx_episodes_air_date_content"
	)
	m := goose.NewGoMigration(
		20261226044925,
		&goose.GoFunc{RunDB: func(ctx context.Context, db *sql.DB) error {
			return replaceIndexConcurrently(ctx, db, "public."+day,
				"CREATE INDEX CONCURRENTLY "+day+" ON public.episodes (air_date DESC) WHERE air_date IS NOT NULL",
				"public."+oldDay)
		}},
		&goose.GoFunc{RunDB: func(ctx context.Context, db *sql.DB) error {
			return replaceIndexConcurrently(ctx, db, "public."+oldDay,
				"CREATE INDEX CONCURRENTLY "+oldDay+" ON public.episodes (air_date DESC, content_id) WHERE air_date IS NOT NULL",
				"public."+day)
		}},
	)
	m.Source = "20261226044925_narrow_episode_air_date_index.go"
	return m
}
