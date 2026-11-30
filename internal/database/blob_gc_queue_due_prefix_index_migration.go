package database

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/pressly/goose/v3"
)

const blobGCQueueDuePrefixIndexVersion int64 = 20261129173206

const (
	blobGCQueueDueIndex       = "blob_gc_queue_due_idx"
	blobGCQueueDuePrefixIndex = "blob_gc_queue_due_prefix_idx"
)

// blobGCQueueDuePrefixIndexMigration orders the queue's index by prefix
// within each not_before. The collector claims the next due prefix with
//
//	WHERE not_before <= now() ORDER BY not_before, prefix LIMIT 1
//
// and blob_gc_queue_due_idx orders by not_before alone, so PostgreSQL sorts
// every row that shares the first due not_before to return one. Prefixes
// queued together share one not_before: on a queue of 308,468 due chapter
// images with the same not_before, each claim read and sorted all of them,
// 144 ms a claim, and the collector held a core for days (#5551). On
// (not_before, prefix) a claim reads the queue in claim order and stops at the
// first row it can lock, with no sort.
//
// The new index replaces the old one, whose single column it starts with, so
// a lookup by not_before alone still has an index. It is larger: each entry
// carries its prefix, and distinct (not_before, prefix) pairs leave B-tree
// deduplication nothing to merge. Both directions build
// before they drop, concurrently, as a Go migration so that a retried run
// keeps the index it built.
func blobGCQueueDuePrefixIndexMigration() *goose.Migration {
	m := goose.NewGoMigration(
		blobGCQueueDuePrefixIndexVersion,
		&goose.GoFunc{RunDB: func(ctx context.Context, db *sql.DB) error {
			return replaceIndexConcurrently(ctx, db, "public."+blobGCQueueDuePrefixIndex,
				"CREATE INDEX CONCURRENTLY "+blobGCQueueDuePrefixIndex+" ON public.blob_gc_queue (not_before, prefix)",
				"public."+blobGCQueueDueIndex)
		}},
		&goose.GoFunc{RunDB: func(ctx context.Context, db *sql.DB) error {
			return replaceIndexConcurrently(ctx, db, "public."+blobGCQueueDueIndex,
				"CREATE INDEX CONCURRENTLY "+blobGCQueueDueIndex+" ON public.blob_gc_queue (not_before)",
				"public."+blobGCQueueDuePrefixIndex)
		}},
	)
	m.Source = fmt.Sprintf("%d_order_blob_gc_queue_due_prefixes.go", blobGCQueueDuePrefixIndexVersion)
	return m
}
