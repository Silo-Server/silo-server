package database

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/pressly/goose/v3"
)

const mediaItemCountIndexVersion int64 = 20261222144606

const (
	mediaItemTypeCreatedIndex        = "idx_media_items_type_created"
	mediaItemTypeCreatedContentIndex = "idx_media_items_type_created_content"
)

// mediaItemCountIndexMigration adds content_id to the (type, created_at)
// index. A list's exact total counts every title of its types created up to
// the page's snapshot, checking each one's library and chapter rows by
// content_id. Without content_id in the index the count read every wide
// media_items row, usually by scanning the whole table; with it, the index
// alone answers.
//
// The new index replaces the old one, whose key it keeps. Every column in it
// was indexed already, so no more updates touch an index than before. Both
// directions build before they drop, concurrently, as a Go migration so that
// a retried run keeps the index it built.
func mediaItemCountIndexMigration() *goose.Migration {
	const key = " ON public.media_items (type, created_at DESC)"
	m := goose.NewGoMigration(
		mediaItemCountIndexVersion,
		&goose.GoFunc{RunDB: func(ctx context.Context, db *sql.DB) error {
			return replaceIndexConcurrently(ctx, db, "public."+mediaItemTypeCreatedContentIndex,
				"CREATE INDEX CONCURRENTLY "+mediaItemTypeCreatedContentIndex+key+" INCLUDE (content_id)",
				"public."+mediaItemTypeCreatedIndex)
		}},
		&goose.GoFunc{RunDB: func(ctx context.Context, db *sql.DB) error {
			return replaceIndexConcurrently(ctx, db, "public."+mediaItemTypeCreatedIndex,
				"CREATE INDEX CONCURRENTLY "+mediaItemTypeCreatedIndex+key,
				"public."+mediaItemTypeCreatedContentIndex)
		}},
	)
	m.Source = fmt.Sprintf("%d_cover_media_item_type_counts.go", mediaItemCountIndexVersion)
	return m
}
