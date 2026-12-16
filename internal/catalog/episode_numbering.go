package catalog

import (
	"context"

	"github.com/jackc/pgx/v5"
)

// EpisodeNumberingSQL is the provider whose season order the episodes row e
// follows, for a file in the media folder folder: the first metadata provider in the
// folder's episode chain whose episode ID e carries, or empty. Episode rows merge
// metadata providers' episodes by number, in the order of that chain, so it is
// the provider whose numbering the row follows. The legacy flat chain applies
// when the folder has no per-level chain, as metadata.ChainRepository.GetChain
// does. Markers (ExternalIDs.EpisodeNumbering, currentAmendHashSQL) and media
// issues read the same numbering through it.
func EpisodeNumberingSQL(folder string) string {
	return `COALESCE((
	    SELECT c.capability_id
	    FROM library_provider_chains c
	    JOIN plugin_installations pi ON pi.id = c.plugin_installation_id
	    WHERE c.media_folder_id = ` + folder + `
	      AND c.capability_type = 'metadata_provider.v1'
	      AND c.enabled AND pi.enabled
	      AND c.content_level = CASE WHEN EXISTS (
	              SELECT 1 FROM library_provider_chains l
	              WHERE l.media_folder_id = c.media_folder_id AND l.content_level = 'episode'
	          ) THEN 'episode' ELSE '' END
	      AND ((c.capability_id = 'tvdb' AND BTRIM(e.tvdb_id) <> '')
	        OR (c.capability_id = 'tmdb' AND BTRIM(e.tmdb_id) <> ''))
	    ORDER BY c.priority
	    LIMIT 1
	), '')`
}

// EpisodeOrderWritesLock orders episode order saves and refresh writes
// against catalog season requests. Take it before locking the series row.
func EpisodeOrderWritesLock(seriesID string) string {
	return "silo:episode-order-writes:" + seriesID
}

const seasonProviderTMDB = "tmdb"

// SeasonRequestOrder captures the saved order and numbering applied to episodes.
// An empty provider means the series follows the default metadata chain.
type SeasonRequestOrder struct {
	Revision   int64
	Provider   string
	Renumbered bool
	// The library chain can change without a series order revision. Compare
	// its inputs at insert without resolving plugins on a second connection.
	chain string
}

// ReadSeasonRequestOrder runs the same check before provider work and in the
// transaction that accepts the request.
func ReadSeasonRequestOrder(ctx context.Context, db interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, seriesID string) (SeasonRequestOrder, error) {
	var order SeasonRequestOrder
	err := db.QueryRow(ctx, `
		SELECT COALESCE((SELECT revision FROM series_episode_orders WHERE series_id = $1), 0),
		    EXISTS (SELECT 1 FROM series_episode_orders o WHERE o.series_id = $1 AND `+renumberingEpisodeOrder+`)
		    OR EXISTS (SELECT 1 FROM episodes e WHERE e.series_id = $1 AND NOT e.unlisted
		               AND (e.provider_numbering <> 'tmdb' OR e.provider_season_number <> e.season_number)),
		    COALESCE((SELECT provider FROM series_episode_orders WHERE series_id = $1 AND provider <> ''),
		        (SELECT f.episode_order_provider
		         FROM media_item_libraries mil
		         JOIN media_folders f ON f.id = mil.media_folder_id
		         WHERE mil.content_id = $1 AND f.enabled AND f.episode_order_provider <> ''
		         ORDER BY f.sort_order, f.id LIMIT 1), ''),
		    COALESCE((SELECT json_agg((f.id, c.content_level, c.priority, c.plugin_installation_id,
		                               c.capability_id, c.enabled, pi.enabled)
		               ORDER BY f.id, c.content_level, c.priority, c.plugin_installation_id, c.capability_id)::text
		        FROM media_item_libraries mil
		        JOIN media_folders f ON f.id = mil.media_folder_id AND f.enabled
		        LEFT JOIN library_provider_chains c ON c.media_folder_id = f.id
		          AND c.content_level IN ('', 'episode') AND c.capability_type = 'metadata_provider.v1'
		        LEFT JOIN plugin_installations pi ON pi.id = c.plugin_installation_id
		        WHERE mil.content_id = $1), '')`, seriesID).Scan(&order.Revision, &order.Renumbered, &order.Provider, &order.chain)
	if order.Provider != "" {
		order.chain = ""
	}
	order.Renumbered = order.Renumbered || (order.Provider != "" && order.Provider != seasonProviderTMDB)
	return order, err
}

func (r *ItemRepository) SeasonRequestOrder(ctx context.Context, seriesID string, defaultProvider func(context.Context, string) (string, error)) (SeasonRequestOrder, error) {
	order, err := ReadSeasonRequestOrder(ctx, r.pool, seriesID)
	if err != nil || order.Renumbered || order.Provider != "" || defaultProvider == nil {
		return order, err
	}
	provider, err := defaultProvider(ctx, seriesID)
	order.Renumbered = provider != "" && provider != seasonProviderTMDB
	return order, err
}
