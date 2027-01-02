package catalog

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/idgen"
	"github.com/Silo-Server/silo-server/internal/models"
)

// VideoRepository persists remote provider videos (trailers, teasers, ...) in
// the item_videos table. A refresh replaces the whole set, mirroring
// ItemRepository.ReplacePeople, or only the refreshed providers' part of it.
type VideoRepository struct {
	pool *pgxpool.Pool
}

// NewVideoRepository creates a video repository backed by the given pool.
func NewVideoRepository(pool *pgxpool.Pool) *VideoRepository {
	return &VideoRepository{pool: pool}
}

const itemVideoColumns = `content_id, provider, provider_key, kind, site, site_key, name, language, is_official, size_hint, published_at, sort_order`

// ReplaceByContentID replaces every stored video for the item with the given
// set in one statement. An empty set clears the item's videos.
func (r *VideoRepository) ReplaceByContentID(ctx context.Context, contentID string, videos []models.ItemVideo) error {
	return r.replace(ctx, contentID, videos, nil, nil)
}

// ReplaceFromProviders replaces the item's stored videos from the given
// providers and leaves other providers' videos alone, except those of a kind
// missing from allowedKinds. A nil allowedKinds allows every kind. Providers
// that list the same hosted video each keep a row, so it stays when one of them
// drops it; reads return it once.
func (r *VideoRepository) ReplaceFromProviders(ctx context.Context, contentID string, videos []models.ItemVideo, providers []string, allowedKinds []string) error {
	if providers == nil {
		providers = []string{} // NULL would replace every provider's videos
	}
	return r.replace(ctx, contentID, videos, providers, allowedKinds)
}

func (r *VideoRepository) replace(ctx context.Context, contentID string, videos []models.ItemVideo, onlyProviders, allowedKinds []string) error {
	contentID = strings.TrimSpace(contentID)
	if contentID == "" {
		return fmt.Errorf("content_id is required")
	}

	// Deduplicate by (provider, provider_key) — ON CONFLICT cannot handle the
	// same row appearing twice within a single INSERT.
	type dedupKey struct {
		Provider    string
		ProviderKey string
	}
	seen := make(map[dedupKey]struct{}, len(videos))
	n := len(videos)
	var (
		ids          = make([]int64, 0, n)
		providers    = make([]string, 0, n)
		providerKeys = make([]string, 0, n)
		kinds        = make([]string, 0, n)
		sites        = make([]string, 0, n)
		siteKeys     = make([]string, 0, n)
		names        = make([]string, 0, n)
		languages    = make([]string, 0, n)
		official     = make([]bool, 0, n)
		sizeHints    = make([]int, 0, n)
		publishedAt  = make([]*time.Time, 0, n)
		sortOrders   = make([]int, 0, n)
	)
	for _, v := range videos {
		key := dedupKey{v.Provider, v.ProviderKey}
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		rowIDStr, err := idgen.NextID()
		if err != nil {
			return fmt.Errorf("generate item video id: %w", err)
		}
		rowID, _ := strconv.ParseInt(rowIDStr, 10, 64)
		ids = append(ids, rowID)
		providers = append(providers, v.Provider)
		providerKeys = append(providerKeys, v.ProviderKey)
		kinds = append(kinds, string(v.Kind))
		sites = append(sites, v.Site)
		siteKeys = append(siteKeys, v.SiteKey)
		names = append(names, v.Name)
		languages = append(languages, v.Language)
		official = append(official, v.IsOfficial)
		sizeHints = append(sizeHints, v.SizeHint)
		publishedAt = append(publishedAt, v.PublishedAt)
		sortOrders = append(sortOrders, len(sortOrders))
	}

	if _, err := r.pool.Exec(ctx, replaceItemVideosSQL, contentID, ids, providers, providerKeys, kinds, sites, siteKeys,
		names, languages, official, sizeHints, publishedAt, sortOrders, onlyProviders, allowedKinds); err != nil {
		return fmt.Errorf("replace videos: %w", err)
	}
	return nil
}

// replaceItemVideosSQL replaces an item's videos in one statement: removed
// deletes the videos the new set does not name, and a video it still names
// keeps its row and is rewritten only when a stored value changed. The deleted
// and upserted keys are disjoint, so the two never touch the same row. kept
// holds the rows of providers outside $14 whose kind $15 allows; a NULL $14
// keeps none and a NULL $15 allows every kind.
const replaceItemVideosSQL = `
	WITH kept AS (
		SELECT v.id FROM item_videos v
		WHERE v.content_id = $1
		  AND v.provider <> ALL($14::text[])
		  AND ($15::text[] IS NULL OR v.kind = ANY($15::text[]))
	), incoming AS (
		SELECT * FROM unnest($2::bigint[], $3::text[], $4::text[], $5::text[], $6::text[], $7::text[],
			$8::text[], $9::text[], $10::bool[], $11::int[], $12::timestamptz[], $13::int[])
			AS t(id, provider, provider_key, kind, site, site_key, name, language, is_official, size_hint, published_at, sort_order)
	), removed AS (
		DELETE FROM item_videos v
		WHERE v.content_id = $1
		  AND NOT EXISTS (
				SELECT 1 FROM incoming i WHERE i.provider = v.provider AND i.provider_key = v.provider_key
		  )
		  AND NOT EXISTS (SELECT 1 FROM kept k WHERE k.id = v.id)
	)
	INSERT INTO item_videos (id, ` + itemVideoColumns + `)
	SELECT i.id, $1, i.provider, i.provider_key, i.kind, i.site, i.site_key, i.name, i.language,
		i.is_official, i.size_hint, i.published_at, i.sort_order
	FROM incoming i
	ON CONFLICT (content_id, provider, provider_key) DO UPDATE SET
		kind = EXCLUDED.kind, site = EXCLUDED.site, site_key = EXCLUDED.site_key,
		name = EXCLUDED.name, language = EXCLUDED.language, is_official = EXCLUDED.is_official,
		size_hint = EXCLUDED.size_hint, published_at = EXCLUDED.published_at,
		sort_order = EXCLUDED.sort_order, updated_at = now()
	WHERE (item_videos.kind, item_videos.site, item_videos.site_key, item_videos.name, item_videos.language,
		item_videos.is_official, item_videos.size_hint, item_videos.published_at, item_videos.sort_order)
		IS DISTINCT FROM
		(EXCLUDED.kind, EXCLUDED.site, EXCLUDED.site_key, EXCLUDED.name, EXCLUDED.language,
		EXCLUDED.is_official, EXCLUDED.size_hint, EXCLUDED.published_at, EXCLUDED.sort_order)`

// videoLibraryConditionSQL keeps the videos whose kind one of the viewer's
// libraries allows. An item stores the kinds any of its libraries allows, so
// each read applies the trailer_kinds of the libraries in scope: $2 lists them
// (NULL for every library) and $3 the disabled ones. An item in no library has
// no setting to apply and keeps all its videos.
const videoLibraryConditionSQL = `(
		EXISTS (
			SELECT 1
			FROM media_item_libraries mil
			JOIN media_folders f ON f.id = mil.media_folder_id
			WHERE mil.content_id = item_videos.content_id
				AND ($2::int[] IS NULL OR mil.media_folder_id = ANY($2::int[]))
				AND mil.media_folder_id <> ALL(COALESCE($3::int[], '{}'))
				AND item_videos.kind = ANY(f.trailer_kinds)
		)
		OR NOT EXISTS (SELECT 1 FROM media_item_libraries mil WHERE mil.content_id = item_videos.content_id)
	)`

// videoLibraryScope resolves the libraries whose trailer_kinds apply to a
// read: the presentation library when the item is opened from one the viewer
// can open, otherwise every library they can open. none means no library is in
// scope. Any library ID can be sent as the presentation library, so one out of
// reach must not change the answer: that would tell whether it holds the item.
func videoLibraryScope(filter AccessFilter) (ids []int, none bool) {
	if filter.PresentationLibraryID != nil {
		if ids, none = filter.LibraryScope([]int{*filter.PresentationLibraryID}); !none {
			return ids, false
		}
	}
	return filter.LibraryScope(nil)
}

// GetByContentID returns the item's videos that the viewer's libraries allow,
// ordered for display: official entries before unofficial within the stored
// sort order.
func (r *VideoRepository) GetByContentID(ctx context.Context, contentID string, filter AccessFilter) ([]models.ItemVideo, error) {
	libraryIDs, none := videoLibraryScope(filter)
	if none {
		return nil, nil
	}
	rows, err := r.pool.Query(ctx, `
		SELECT id, `+itemVideoColumns+`
		FROM item_videos
		WHERE content_id = $1 AND `+videoLibraryConditionSQL+`
		ORDER BY sort_order, id`, contentID, libraryIDs, filter.DisabledLibraryIDs)
	if err != nil {
		return nil, fmt.Errorf("query item videos: %w", err)
	}
	defer rows.Close()
	return scanItemVideos(rows)
}

// ListByContentIDs is GetByContentID for a batch of items, keyed by
// content_id. Items without videos are absent from the map.
func (r *VideoRepository) ListByContentIDs(ctx context.Context, contentIDs []string, filter AccessFilter) (map[string][]models.ItemVideo, error) {
	libraryIDs, none := videoLibraryScope(filter)
	if len(contentIDs) == 0 || none {
		return map[string][]models.ItemVideo{}, nil
	}
	rows, err := r.pool.Query(ctx, `
		SELECT id, `+itemVideoColumns+`
		FROM item_videos
		WHERE content_id = ANY($1) AND `+videoLibraryConditionSQL+`
		ORDER BY content_id, sort_order, id`, contentIDs, libraryIDs, filter.DisabledLibraryIDs)
	if err != nil {
		return nil, fmt.Errorf("query item videos batch: %w", err)
	}
	defer rows.Close()

	videos, err := scanItemVideos(rows)
	if err != nil {
		return nil, err
	}
	result := make(map[string][]models.ItemVideo, len(contentIDs))
	for _, v := range videos {
		result[v.ContentID] = append(result[v.ContentID], v)
	}
	return result, nil
}

// scanItemVideos reads rows and puts them in display order: by kind, official
// before unofficial, then query order. Each refresh numbers its own videos, so
// sort_order alone would mix those of providers refreshed at different times.
// A hosted video that several providers list is returned once per item.
func scanItemVideos(rows pgx.Rows) ([]models.ItemVideo, error) {
	var videos []models.ItemVideo
	for rows.Next() {
		var v models.ItemVideo
		var kind string
		if err := rows.Scan(&v.ID, &v.ContentID, &v.Provider, &v.ProviderKey, &kind, &v.Site, &v.SiteKey,
			&v.Name, &v.Language, &v.IsOfficial, &v.SizeHint, &v.PublishedAt, &v.SortOrder); err != nil {
			return nil, fmt.Errorf("scan item video: %w", err)
		}
		v.Kind = models.ExtraKind(kind)
		videos = append(videos, v)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate item videos: %w", err)
	}
	slices.SortStableFunc(videos, func(a, b models.ItemVideo) int {
		if byKind := slices.Index(models.AllExtraKinds, a.Kind) - slices.Index(models.AllExtraKinds, b.Kind); byKind != 0 {
			return byKind
		}
		switch {
		case a.IsOfficial == b.IsOfficial:
			return 0
		case a.IsOfficial:
			return -1
		default:
			return 1
		}
	})
	type hostedVideo struct{ contentID, site, siteKey string }
	seen := make(map[hostedVideo]bool, len(videos))
	videos = slices.DeleteFunc(videos, func(v models.ItemVideo) bool {
		key := hostedVideo{v.ContentID, strings.ToLower(v.Site), v.SiteKey}
		duplicate := v.SiteKey != "" && seen[key]
		seen[key] = true
		return duplicate
	})
	return videos, nil
}
