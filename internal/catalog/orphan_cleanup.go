package catalog

import (
	"context"
	"fmt"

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

const orphanedMediaItemSafetyConditions = `NOT EXISTS (
	SELECT 1 FROM public.media_item_libraries mil
	WHERE mil.content_id = mi.content_id
  )
  AND NOT EXISTS (
	SELECT 1 FROM public.media_files mf
	WHERE mf.content_id = mi.content_id
  )
  AND NOT EXISTS (
	SELECT 1 FROM public.episodes e
	WHERE e.series_id = mi.content_id
  )
  AND NOT EXISTS (
	SELECT 1 FROM public.seasons s
	WHERE s.series_id = mi.content_id
  )
  AND NOT EXISTS (
	SELECT 1 FROM public.library_collection_items lci
	WHERE lci.media_item_id = mi.content_id
  )
  AND NOT EXISTS (
	SELECT 1 FROM public.abs_bookmarks ab
	WHERE ab.library_item_id = mi.content_id
  )
  AND NOT EXISTS (
	SELECT 1 FROM public.abs_playback_sessions aps
	WHERE aps.content_id = mi.content_id
  )
  AND NOT EXISTS (
	SELECT 1 FROM public.abs_rss_feeds arf
	WHERE arf.library_item_id = mi.content_id
  )
  AND NOT EXISTS (
	SELECT 1 FROM public.downloads d
	WHERE d.content_id = mi.content_id
  )
  AND NOT EXISTS (
	SELECT 1 FROM public.admin_playback_history pha
	WHERE pha.media_item_id = mi.content_id
  )
  AND NOT EXISTS (
	SELECT 1 FROM public.podcast_feeds pf
	WHERE pf.media_item_id = mi.content_id
  )
  AND NOT EXISTS (
	SELECT 1 FROM public.user_favorites uf
	WHERE uf.media_item_id = mi.content_id
  )
  AND NOT EXISTS (
	SELECT 1 FROM public.user_downloads ud
	WHERE ud.media_item_id = mi.content_id
  )
  AND NOT EXISTS (
	SELECT 1 FROM public.user_history_hidden_items uhhi
	WHERE uhhi.media_item_id = mi.content_id
  )
  AND NOT EXISTS (
	SELECT 1 FROM public.user_home_item_dismissals uhid
	WHERE uhid.media_item_id = mi.content_id
  )
  AND NOT EXISTS (
	SELECT 1 FROM public.user_home_item_dismissals uhid_series
	WHERE uhid_series.series_id = mi.content_id
  )
  AND NOT EXISTS (
	SELECT 1 FROM public.user_dropped_series uds
	WHERE uds.series_id = mi.content_id
  )
  AND NOT EXISTS (
	SELECT 1 FROM public.profile_series_notification_mutes psnm
	WHERE psnm.series_id = mi.content_id
  )
  AND NOT EXISTS (
	SELECT 1 FROM public.user_audio_preferences uap
	WHERE uap.series_id = mi.content_id
  )
  AND NOT EXISTS (
	SELECT 1 FROM public.user_personal_collection_items upci
	WHERE upci.media_item_id = mi.content_id
  )
  AND NOT EXISTS (
	SELECT 1 FROM public.user_ratings ur
	WHERE ur.media_item_id = mi.content_id
  )
  AND NOT EXISTS (
	SELECT 1 FROM public.user_not_interested uni
	WHERE uni.media_item_id = mi.content_id
  )
  AND NOT EXISTS (
	SELECT 1 FROM public.user_series_playback_preferences uspp
	WHERE uspp.series_id = mi.content_id
  )
  AND NOT EXISTS (
	SELECT 1 FROM public.user_subtitle_preferences usp
	WHERE usp.series_id = mi.content_id
  )
  AND NOT EXISTS (
	SELECT 1 FROM public.user_watch_history uwh
	WHERE uwh.media_item_id = mi.content_id
  )
  AND NOT EXISTS (
	SELECT 1 FROM public.user_watch_progress uwp
	WHERE uwp.media_item_id = mi.content_id
  )
  AND NOT EXISTS (
	SELECT 1 FROM public.user_watchlist uwl
	WHERE uwl.media_item_id = mi.content_id
  )
  AND NOT EXISTS (
	SELECT 1 FROM public.watch_provider_list_items wpli
	WHERE wpli.media_item_id = mi.content_id
  )
  AND NOT EXISTS (
	SELECT 1 FROM public.watch_provider_rating_items wpri
	WHERE wpri.media_item_id = mi.content_id
  )
  AND NOT EXISTS (
	SELECT 1 FROM public.watch_provider_dropped_items wpdi
	WHERE wpdi.series_id = mi.content_id
  )
  AND NOT EXISTS (
	SELECT 1 FROM public.watch_provider_history_exports wphe
	WHERE wphe.media_item_id = mi.content_id
  )
  AND NOT EXISTS (
	SELECT 1 FROM public.watch_provider_scrobble_sessions wpss
	WHERE wpss.media_item_id = mi.content_id
  )
  AND NOT EXISTS (
	SELECT 1 FROM public.watch_together_rooms wtr
	WHERE wtr.selected_content_id = mi.content_id
  )
  AND NOT EXISTS (
	SELECT 1 FROM public.watch_together_suggestions wts
	WHERE wts.content_id = mi.content_id
  )
  AND NOT EXISTS (
	SELECT 1 FROM public.webhook_sync_item_state wsis
	WHERE wsis.media_item_id = mi.content_id
  )`

const orphanedProvisionalMediaItemConditions = `mi.status IN ('pending', 'unmatched', 'ambiguous')
  AND ` + orphanedMediaItemSafetyConditions

const orphanedProvisionalMediaItemPredicate = `
	WHERE ` + orphanedProvisionalMediaItemConditions

const deleteOrphanedProvisionalBatchSQL = `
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

const deleteUnreferencedMediaItemSQL = `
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

// unusedContentIDsSQL adds, to the references that keep an orphaned item, the
// item itself and what may go with an item but follows one that is renamed. Some
// of those tables have no index on the ID, so each is read once for all IDs.
const unusedContentIDsSQL = `
	SELECT mi.content_id
	FROM unnest($1::text[]) AS mi(content_id)
	WHERE mi.content_id <> ALL (ARRAY(
		SELECT content_id FROM public.media_items WHERE content_id = ANY($1)
		UNION ALL SELECT item_id FROM public.movie_availability WHERE item_id = ANY($1)
		UNION ALL SELECT content_id FROM public.media_transfers WHERE content_id = ANY($1)
		UNION ALL SELECT content_id FROM public.playback_shuffle_items WHERE content_id = ANY($1)
		UNION ALL SELECT media_item_id FROM public.playback_start_refusals WHERE media_item_id = ANY($1)
		UNION ALL SELECT content_id FROM public.watch_together_dismissals WHERE content_id = ANY($1)
		UNION ALL SELECT content_id FROM public.watch_together_history WHERE content_id = ANY($1)
		UNION ALL SELECT media_item_id FROM public.watchlist_title_promotions WHERE media_item_id = ANY($1)
	  ))
	  AND ` + orphanedMediaItemSafetyConditions

// UnusedContentIDs returns those of contentIDs that nothing refers to, so a
// movie can take another ID without a rename. User state names a content ID
// without a foreign key, and outlives an item deleted with its library.
func (r *ItemRepository) UnusedContentIDs(ctx context.Context, contentIDs []string) ([]string, error) {
	rows, err := r.pool.Query(ctx, unusedContentIDsSQL, contentIDs)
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
