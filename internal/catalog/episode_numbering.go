package catalog

import (
	"context"
	"encoding/json"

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
	chain        string
	UsesFallback bool
}

// EpisodeProvider is one candidate in the season request snapshot.
// Fallback candidates use the capability manifest for eligibility and rank.
type EpisodeProvider struct {
	Folder       int
	Installation int
	Slug         string
	Builtin      bool
	Priority     int
	Fallback     bool
	Metadata     json.RawMessage
}

// episodeProviderCandidates resolves the per-level or legacy episode chain
// for folders(id) and installations(id, kind). Default providers need their manifest
// checked by metadata.
const episodeProviderCandidates = `entries AS (
			SELECT c.* FROM library_provider_chains c JOIN folders f ON f.id = c.media_folder_id
			WHERE c.capability_type = 'metadata_provider.v1'
			  AND c.content_level = CASE WHEN EXISTS (
				SELECT 1 FROM library_provider_chains l WHERE l.media_folder_id = f.id AND l.content_level = 'episode'
			  ) THEN 'episode' ELSE '' END
		), fallback AS (
			SELECT id FROM folders f WHERE NOT EXISTS (
				SELECT 1 FROM entries e WHERE e.media_folder_id = f.id AND e.enabled)
		), candidates AS (
			SELECT e.media_folder_id AS folder, pi.id AS installation, e.capability_id AS slug,
			       pi.kind = 'builtin' AS builtin, e.priority, false AS fallback, NULL::jsonb AS metadata
			FROM entries e JOIN installations pi ON pi.id = e.plugin_installation_id
			WHERE e.enabled
			UNION ALL
			SELECT f.id, pi.id, pc.capability_id, pi.kind = 'builtin', 0, true, pc.metadata
			FROM fallback f CROSS JOIN plugin_capabilities pc
			JOIN installations pi ON pi.id = pc.plugin_installation_id
			WHERE pc.capability_type = 'metadata_provider.v1'
			  AND NOT (pi.kind = 'builtin' AND EXISTS (
			    SELECT 1 FROM entries e WHERE e.media_folder_id = f.id
			      AND e.plugin_installation_id = pi.id AND e.capability_id = pc.capability_id))
		)`

// Season requests and episode date writes must see the same enabled
// installations, including legacy chains and manifest-ranked fallbacks.
const episodeProviderCandidatesSQL = `
		WITH folders AS (
			SELECT f.id, f.episode_order_provider, f.sort_order
			FROM media_item_libraries mil JOIN media_folders f ON f.id = mil.media_folder_id
			WHERE mil.content_id = $1 AND f.enabled
		), installations AS (
			SELECT id, kind FROM plugin_installations WHERE enabled
		), ` + episodeProviderCandidates

const episodeProviderChainSQL = `COALESCE((SELECT json_agg(c ORDER BY folder, priority, installation, slug)::text
		              FROM candidates c), '')`

// ReadSeasonRequestOrder runs the same check before provider work and in the
// transaction that accepts the request.
func ReadSeasonRequestOrder(ctx context.Context, db interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, seriesID string) (SeasonRequestOrder, error) {
	var order SeasonRequestOrder
	err := db.QueryRow(ctx, episodeProviderCandidatesSQL+`
		SELECT COALESCE((SELECT revision FROM series_episode_orders WHERE series_id = $1), 0),
		    EXISTS (SELECT 1 FROM series_episode_orders o WHERE o.series_id = $1 AND `+renumberingEpisodeOrder+`)
		    OR EXISTS (SELECT 1 FROM episodes e WHERE e.series_id = $1 AND NOT e.unlisted
		               AND (e.provider_numbering <> 'tmdb' OR e.provider_season_number <> e.season_number)),
		    COALESCE((SELECT provider FROM series_episode_orders WHERE series_id = $1 AND provider <> ''),
		        (SELECT episode_order_provider FROM folders WHERE episode_order_provider <> ''
		         ORDER BY sort_order, id LIMIT 1), ''),
		    EXISTS (SELECT 1 FROM fallback),
		    `+episodeProviderChainSQL, seriesID).Scan(&order.Revision, &order.Renumbered, &order.Provider, &order.UsesFallback, &order.chain)
	if order.Provider != "" {
		order.chain = ""
		order.UsesFallback = false
	}
	order.Renumbered = order.Renumbered || (order.Provider != "" && order.Provider != seasonProviderTMDB)
	return order, err
}

func (r *ItemRepository) SeasonRequestOrder(ctx context.Context, seriesID string, defaultProvider func([]EpisodeProvider) (string, error)) (SeasonRequestOrder, error) {
	order, err := ReadSeasonRequestOrder(ctx, r.pool, seriesID)
	if err != nil || order.Renumbered || order.Provider != "" || defaultProvider == nil {
		return order, err
	}
	// Resolve only what the insert will compare. A second query could see
	// a temporary chain change that gets reverted before insertion.
	candidates, err := episodeProviders(order.chain)
	if err != nil {
		return order, err
	}
	provider, err := defaultProvider(candidates)
	order.Renumbered = provider != "" && provider != seasonProviderTMDB
	return order, err
}

func episodeProviders(chain string) ([]EpisodeProvider, error) {
	var candidates []EpisodeProvider
	if chain != "" {
		if err := json.Unmarshal([]byte(chain), &candidates); err != nil {
			return nil, err
		}
	}
	return candidates, nil
}

// currentEpisodeProviders takes no library lock. A chain saved after this read
// is one saved after the refresh, and a lock would make scans, library edits
// and splits wait on, or deadlock with, every refresh that moves a date.
func currentEpisodeProviders(ctx context.Context, tx pgx.Tx, seriesID string) ([]EpisodeProvider, error) {
	var chain string
	if err := tx.QueryRow(ctx, episodeProviderCandidatesSQL+" SELECT "+episodeProviderChainSQL, seriesID).Scan(&chain); err != nil {
		return nil, err
	}
	return episodeProviders(chain)
}
