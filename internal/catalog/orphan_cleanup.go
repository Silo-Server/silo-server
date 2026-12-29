package catalog

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const defaultOrphanedProvisionalCleanupBatchSize = 1000

// HasVideoPlaybackSQL checks the media_items row mi. A series delete also
// cascades to its episodes, whose IDs are recorded instead of the series ID.
// The trash sweep uses the same test so it can discard the expired file rows
// while leaving the title available to history.
const HasVideoPlaybackSQL = `(mi.type IN ('movie', 'series') AND EXISTS (
	SELECT 1 FROM (
		SELECT mi.content_id
		UNION ALL
		SELECT e.content_id FROM episodes e WHERE e.series_id = mi.content_id
	) target
	WHERE EXISTS (SELECT 1 FROM admin_playback_history h WHERE h.media_item_id = target.content_id)
	   OR EXISTS (SELECT 1 FROM user_watch_history h WHERE h.media_item_id = target.content_id)
	   OR EXISTS (SELECT 1 FROM user_watch_progress p WHERE p.media_item_id = target.content_id)
))`

// contentIDColumn is a column that holds the content ID of a media item.
type contentIDColumn struct{ table, column string }

// mediaItemReferences keep an item without files: its children, and user and
// sync state that names it.
var mediaItemReferences = []contentIDColumn{
	{"media_item_libraries", "content_id"},
	{"media_files", "content_id"},
	{"episodes", "series_id"},
	{"seasons", "series_id"},
	{"library_collection_items", "media_item_id"},
	{"abs_bookmarks", "library_item_id"},
	{"abs_playback_sessions", "content_id"},
	{"abs_rss_feeds", "library_item_id"},
	{"downloads", "content_id"},
	{"admin_playback_history", "media_item_id"},
	{"podcast_feeds", "media_item_id"},
	{"user_favorites", "media_item_id"},
	{"user_downloads", "media_item_id"},
	{"user_history_hidden_items", "media_item_id"},
	{"user_home_item_dismissals", "media_item_id"},
	{"user_home_item_dismissals", "series_id"},
	{"user_dropped_series", "series_id"},
	{"profile_series_notification_mutes", "series_id"},
	{"user_audio_preferences", "series_id"},
	{"user_personal_collection_items", "media_item_id"},
	{"user_ratings", "media_item_id"},
	{"user_not_interested", "media_item_id"},
	{"user_series_playback_preferences", "series_id"},
	{"user_subtitle_preferences", "series_id"},
	{"user_watch_history", "media_item_id"},
	{"user_watch_progress", "media_item_id"},
	{"user_watchlist", "media_item_id"},
	{"watch_provider_list_items", "media_item_id"},
	{"watch_provider_rating_items", "media_item_id"},
	{"watch_provider_dropped_items", "series_id"},
	{"watch_provider_history_exports", "media_item_id"},
	{"watch_provider_scrobble_sessions", "media_item_id"},
	{"watch_together_rooms", "selected_content_id"},
	{"watch_together_suggestions", "content_id"},
	{"webhook_sync_item_state", "media_item_id"},
}

// orphanedMediaItemSafetyConditions holds for a row of media_items (mi) that
// nothing refers to.
var orphanedMediaItemSafetyConditions = func() string {
	conditions := make([]string, len(mediaItemReferences))
	for i, ref := range mediaItemReferences {
		conditions[i] = `NOT EXISTS (SELECT 1 FROM public.` + ref.table + ` ref WHERE ref.` + ref.column + ` = mi.content_id)`
	}
	return strings.Join(conditions, `
  AND `)
}()

var orphanedProvisionalMediaItemConditions = `mi.status IN ('pending', 'unmatched', 'ambiguous')
  AND ` + orphanedMediaItemSafetyConditions

var orphanedProvisionalMediaItemPredicate = `
	WHERE ` + orphanedProvisionalMediaItemConditions

var deleteOrphanedProvisionalBatchSQL = `
	WITH candidates AS (
		SELECT mi.content_id
		FROM public.media_items mi
		` + orphanedProvisionalMediaItemPredicate + `
		ORDER BY mi.content_id ASC
		LIMIT $1
	)
	DELETE FROM public.media_items mi
	USING candidates c
	WHERE mi.content_id = c.content_id
	RETURNING mi.content_id
`

var deleteUnreferencedMediaItemSQL = `
	DELETE FROM public.media_items mi
	WHERE mi.content_id = $1
	  AND ` + orphanedMediaItemSafetyConditions + `
	RETURNING mi.content_id
`

// DeleteIfUnreferenced deletes one media item only while nothing references
// it: no file, library membership, episode, season, or durable user or sync
// state. It reports whether the item was deleted. Creators that may share a
// deterministic content_id use it to undo their own write without removing an
// item another writer has since linked.
func (r *ItemRepository) DeleteIfUnreferenced(ctx context.Context, contentID string) (bool, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("begin unreferenced item delete tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	rows, err := tx.Query(ctx, deleteUnreferencedMediaItemSQL, contentID)
	if err != nil {
		return false, fmt.Errorf("deleting unreferenced media item: %w", err)
	}
	deletedIDs, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return false, fmt.Errorf("collecting deleted media item: %w", err)
	}
	if err := EnqueueSearchIndexDeletes(ctx, tx, deletedIDs); err != nil {
		return false, fmt.Errorf("enqueueing catalog search delete: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("commit unreferenced item delete tx: %w", err)
	}
	return len(deletedIDs) > 0, nil
}

// unusedContentIDsSQL adds, to the references that keep an item, the item itself
// and what may go with an item but follows one that is renamed.
//
// Some of those tables have no index on the ID. So this reads each table once
// for all IDs, where anti-joins like the ones above read some once per ID.
var unusedContentIDsSQL = func() string {
	columns := slices.Concat(mediaItemReferences, []contentIDColumn{
		{"media_items", "content_id"},
		{"movie_availability", "item_id"},
		{"media_transfers", "content_id"},
		{"playback_shuffle_items", "content_id"},
		{"playback_start_refusals", "media_item_id"},
		{"watch_together_dismissals", "content_id"},
		{"watch_together_history", "content_id"},
		{"watchlist_title_promotions", "media_item_id"},
	})
	used := make([]string, len(columns))
	for i, ref := range columns {
		used[i] = `SELECT ` + ref.column + ` FROM public.` + ref.table + ` WHERE ` + ref.column + ` = ANY($1)`
	}
	return `SELECT id FROM unnest($1::text[]) AS id WHERE id <> ALL (ARRAY(
	` + strings.Join(used, `
	UNION ALL `) + `
))`
}()

// UnusedContentIDs returns those of contentIDs that nothing refers to, so a
// movie can take another ID without a rename. User state names a content ID
// without a foreign key, and outlives an item deleted with its library.
func UnusedContentIDs(ctx context.Context, db searchQuerier, contentIDs []string) ([]string, error) {
	rows, err := db.Query(ctx, unusedContentIDsSQL, contentIDs)
	if err != nil {
		return nil, fmt.Errorf("finding unused content IDs: %w", err)
	}
	unused, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("collecting unused content IDs: %w", err)
	}
	return unused, nil
}

type OrphanedProvisionalCleanupStats struct {
	Candidates int
	Deleted    int
}

type OrphanedProvisionalCleaner struct {
	pool *pgxpool.Pool
}

func NewOrphanedProvisionalCleaner(pool *pgxpool.Pool) *OrphanedProvisionalCleaner {
	return &OrphanedProvisionalCleaner{pool: pool}
}

func (c *OrphanedProvisionalCleaner) Cleanup(ctx context.Context, batchSize int) (OrphanedProvisionalCleanupStats, error) {
	var stats OrphanedProvisionalCleanupStats
	if c == nil || c.pool == nil {
		return stats, fmt.Errorf("orphaned provisional cleanup is not configured")
	}
	if batchSize <= 0 {
		batchSize = defaultOrphanedProvisionalCleanupBatchSize
	}

	if err := c.pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM public.media_items mi `+orphanedProvisionalMediaItemPredicate,
	).Scan(&stats.Candidates); err != nil {
		return stats, fmt.Errorf("counting orphaned provisional media items: %w", err)
	}

	for {
		deletedIDs, err := c.cleanupBatch(ctx, batchSize)
		if err != nil {
			return stats, fmt.Errorf("deleting orphaned provisional media items: %w", err)
		}

		stats.Deleted += len(deletedIDs)
		if len(deletedIDs) < batchSize {
			break
		}
	}

	return stats, nil
}

func (c *OrphanedProvisionalCleaner) cleanupBatch(ctx context.Context, batchSize int) ([]string, error) {
	tx, err := c.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	rows, err := tx.Query(ctx, deleteOrphanedProvisionalBatchSQL, batchSize)
	if err != nil {
		return nil, err
	}
	deletedIDs, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("collecting deleted orphaned provisional IDs: %w", err)
	}
	if err := EnqueueSearchIndexDeletes(ctx, tx, deletedIDs); err != nil {
		return nil, fmt.Errorf("enqueueing catalog search orphaned provisional deletes: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return deletedIDs, nil
}
