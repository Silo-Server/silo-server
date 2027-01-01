package catalog

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/Silo-Server/silo-server/internal/bookid"
	"github.com/Silo-Server/silo-server/internal/contentid"
)

// resolvableAliasProviders are the providers ResolveProviderAliases matches.
var resolvableAliasProviders = []string{contentid.ProviderTMDB, contentid.ProviderIMDB, contentid.ProviderTVDB}

// ProviderAlias is one provider ID of a title the caller tracks outside the
// catalog (a watchlisted title the library may not have yet). Key groups the
// aliases of one title; the catalog never interprets it.
type ProviderAlias struct {
	Key        int64
	MediaType  string // "movie" or "series"
	Provider   string // "tmdb", "imdb" or "tvdb"
	ProviderID string
}

// resolveProviderAliasesSQL matches each alias against a catalog item's
// current provider columns, its media_item_provider_ids rows, and the values
// its providers rejected (stale_media_ids), so a library item that carries or
// once carried a since-deleted duplicate ID still matches. Each source is its
// own branch so every lookup uses its index. Only items of the alias's media
// type with a row in an enabled folder count, or in a disabled one when
// enabled is false. Each row reports whether a TMDB alias matched and the
// item's own provider IDs (columns and durable rows, as "provider:id"), which
// ResolveProviderAliases checks an IMDb or TVDB match against. Values a
// provider rejected are not the item's IDs, so they are left out of that list.
func resolveProviderAliasesSQL(enabled bool) string {
	return `
		WITH requested(key, media_type, provider, provider_id) AS (
			SELECT * FROM unnest($1::bigint[], $2::text[], $3::text[], $4::text[])
		),
		matches(key, media_type, provider, content_id) AS (
			SELECT r.key, r.media_type, r.provider, mi.content_id
			FROM requested r
			JOIN media_items mi ON r.provider = 'tmdb' AND mi.tmdb_id <> '' AND mi.tmdb_id = r.provider_id
			UNION
			SELECT r.key, r.media_type, r.provider, mi.content_id
			FROM requested r
			JOIN media_items mi ON r.provider = 'imdb' AND mi.imdb_id <> '' AND mi.imdb_id = r.provider_id
			UNION
			SELECT r.key, r.media_type, r.provider, mi.content_id
			FROM requested r
			JOIN media_items mi ON r.provider = 'tvdb' AND mi.tvdb_id <> '' AND mi.tvdb_id = r.provider_id
			UNION
			SELECT r.key, r.media_type, r.provider, mip.content_id
			FROM requested r
			JOIN media_item_provider_ids mip
			  ON mip.provider = r.provider
			 AND mip.provider_id = r.provider_id
			 AND mip.item_type = r.media_type
			UNION
			SELECT r.key, r.media_type, r.provider, s.content_id
			FROM requested r
			JOIN stale_media_ids s ON s.provider = r.provider AND s.provider_id = r.provider_id
		)
		SELECT m.key, mi.content_id, mi.type, bool_or(m.provider = 'tmdb'),
		       ARRAY(
		           SELECT DISTINCT own.provider || ':' || own.provider_id
		           FROM (
		               SELECT 'tmdb', mi.tmdb_id
		               UNION ALL SELECT 'imdb', mi.imdb_id
		               UNION ALL SELECT 'tvdb', mi.tvdb_id
		               UNION ALL
		               SELECT mip.provider, mip.provider_id
		               FROM media_item_provider_ids mip
		               WHERE mip.content_id = mi.content_id AND mip.provider IN ('tmdb', 'imdb', 'tvdb')
		           ) own(provider, provider_id)
		           WHERE own.provider_id <> ''
		       )
		FROM matches m
		JOIN media_items mi ON mi.content_id = m.content_id AND mi.type = m.media_type
		WHERE EXISTS (
			SELECT 1
			FROM media_item_libraries mil
			JOIN media_folders mf ON mf.id = mil.media_folder_id
			WHERE mil.content_id = mi.content_id
			  AND mf.enabled = ` + strconv.FormatBool(enabled) + `
		)
		GROUP BY m.key, mi.content_id
		ORDER BY m.key, mi.content_id`
}

// ResolveProviderAliases returns, per alias key, every distinct catalog item
// any of the key's aliases matches (see resolveProviderAliasesSQL). Unlike
// LookupExternalIDs, which keeps the best match per candidate, it returns all
// of them: a caller must see that the library holds a title twice rather than
// silently pick one copy. Keys with no match are absent from the result, and
// each key's content IDs are sorted.
//
// A TMDB alias match always counts. An IMDb or TVDB match counts only when the
// item is not another title by its type's anchor precedence (see
// IdentityProviderIDsContradict): a movie holding a different TMDB ID is
// another movie that shares a stale or wrong ID, while a series sharing the
// title's TVDB ID is the same show whatever its TMDB ID.
func (r *ItemRepository) ResolveProviderAliases(ctx context.Context, aliases []ProviderAlias) (map[int64][]string, error) {
	return ResolveProviderAliasesOn(ctx, r.pool, aliases)
}

// ResolveProviderAliasesOn is ResolveProviderAliases on q, so a caller can
// resolve inside its own transaction.
func ResolveProviderAliasesOn(ctx context.Context, q rowQuerier, aliases []ProviderAlias) (map[int64][]string, error) {
	return resolveProviderAliases(ctx, q, aliases, true)
}

// ResolveDisabledProviderAliasesOn is ResolveProviderAliasesOn for items in
// disabled folders. Nothing there is available to anyone; it tells a title
// whose folder is turned off from one that is gone.
func ResolveDisabledProviderAliasesOn(ctx context.Context, q rowQuerier, aliases []ProviderAlias) (map[int64][]string, error) {
	return resolveProviderAliases(ctx, q, aliases, false)
}

func resolveProviderAliases(ctx context.Context, q rowQuerier, aliases []ProviderAlias, enabled bool) (map[int64][]string, error) {
	keys := make([]int64, 0, len(aliases))
	mediaTypes := make([]string, 0, len(aliases))
	providers := make([]string, 0, len(aliases))
	providerIDs := make([]string, 0, len(aliases))
	titleIDs := make(map[int64]map[string][]string)
	for _, alias := range aliases {
		provider := strings.ToLower(strings.TrimSpace(alias.Provider))
		providerID := strings.TrimSpace(alias.ProviderID)
		if providerID == "" || !slices.Contains(resolvableAliasProviders, provider) {
			continue
		}
		keys = append(keys, alias.Key)
		mediaTypes = append(mediaTypes, alias.MediaType)
		providers = append(providers, provider)
		providerIDs = append(providerIDs, providerID)
		if titleIDs[alias.Key] == nil {
			titleIDs[alias.Key] = make(map[string][]string)
		}
		titleIDs[alias.Key][provider] = append(titleIDs[alias.Key][provider], providerID)
	}
	out := make(map[int64][]string)
	if len(keys) == 0 {
		return out, nil
	}
	rows, err := q.Query(ctx, resolveProviderAliasesSQL(enabled), keys, mediaTypes, providers, providerIDs)
	if err != nil {
		return nil, fmt.Errorf("resolving provider aliases: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var key int64
		var contentID, itemType string
		var tmdbMatched bool
		var own []string
		if err := rows.Scan(&key, &contentID, &itemType, &tmdbMatched, &own); err != nil {
			return nil, fmt.Errorf("scanning provider alias match: %w", err)
		}
		if !tmdbMatched {
			itemIDs := make(map[string][]string)
			for _, pair := range own {
				provider, id, _ := strings.Cut(pair, ":")
				if id = strings.TrimSpace(id); id != "" {
					itemIDs[provider] = append(itemIDs[provider], id)
				}
			}
			if identityProviderIDSetsContradict(itemType, titleIDs[key], itemIDs) {
				continue
			}
		}
		out[key] = append(out[key], contentID)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating provider alias matches: %w", err)
	}
	return out, nil
}

// ResolveProviderIDsOn returns, per alias key, the catalog items of any other
// media type, such as audiobooks, that carry one of the key's provider IDs and
// have a row in an enabled folder, or in a disabled one when enabled is false.
// Each key's content IDs are sorted.
//
// Any shared ID is a match. The providers of these types name an edition, and
// a library that has another edition of a book has the book.
func ResolveProviderIDsOn(ctx context.Context, q rowQuerier, aliases []ProviderAlias, enabled bool) (map[int64][]string, error) {
	out := make(map[int64][]string)
	if len(aliases) == 0 {
		return out, nil
	}
	keys := make([]int64, len(aliases))
	mediaTypes, providers, ids := make([]string, len(aliases)), make([]string, len(aliases)), make([]string, len(aliases))
	for i, alias := range aliases {
		keys[i], mediaTypes[i] = alias.Key, alias.MediaType
		providers[i] = strings.ToLower(strings.TrimSpace(alias.Provider))
		ids[i] = bookid.CanonicalProviderID(providers[i], strings.TrimSpace(alias.ProviderID)) // as the catalog stores it
	}
	rows, err := q.Query(ctx, `
		SELECT DISTINCT r.key, mi.content_id
		FROM unnest($1::bigint[], $2::text[], $3::text[], $4::text[]) AS r(key, media_type, provider, provider_id)
		JOIN media_item_provider_ids mip ON mip.provider = r.provider AND mip.provider_id = r.provider_id AND mip.item_type = r.media_type
		JOIN media_items mi ON mi.content_id = mip.content_id AND mi.type = r.media_type
		WHERE EXISTS (
			SELECT 1 FROM media_item_libraries mil JOIN media_folders mf ON mf.id = mil.media_folder_id
			WHERE mil.content_id = mi.content_id AND mf.enabled = $5)
		ORDER BY r.key, mi.content_id`, keys, mediaTypes, providers, ids, enabled)
	if err != nil {
		return nil, fmt.Errorf("resolving provider ids: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var key int64
		var contentID string
		if err := rows.Scan(&key, &contentID); err != nil {
			return nil, fmt.Errorf("scanning provider id match: %w", err)
		}
		out[key] = append(out[key], contentID)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating provider id matches: %w", err)
	}
	return out, nil
}

// ItemProviderAliasesForIDs returns the current and former provider IDs of
// the requested movies and series. Each alias carries its media type.
func (r *ItemRepository) ItemProviderAliasesForIDs(ctx context.Context, contentIDs []string) ([]ProviderAlias, error) {
	return itemProviderAliases(ctx, r.pool, contentIDs)
}

// ItemProviderAliasesOn reads one item's type and aliases in the caller's
// transaction. An item without aliases returns an empty media type.
func ItemProviderAliasesOn(ctx context.Context, q rowQuerier, contentID string) (string, []ProviderAlias, error) {
	aliases, err := itemProviderAliases(ctx, q, []string{contentID})
	if err != nil || len(aliases) == 0 {
		return "", nil, err
	}
	return aliases[0].MediaType, aliases, nil
}

func itemProviderAliases(ctx context.Context, q rowQuerier, contentIDs []string) ([]ProviderAlias, error) {
	rows, err := q.Query(ctx, `
		WITH item AS (
			SELECT content_id, type, tmdb_id, imdb_id, tvdb_id
			FROM media_items
			WHERE content_id = ANY($1) AND type IN ('movie', 'series')
		)
		SELECT item.type, v.provider, v.provider_id
		FROM item
		CROSS JOIN LATERAL (
			SELECT 'tmdb' AS provider, item.tmdb_id AS provider_id
			UNION SELECT 'imdb', item.imdb_id
			UNION SELECT 'tvdb', item.tvdb_id
			UNION SELECT mip.provider, mip.provider_id
			      FROM media_item_provider_ids mip
			      WHERE mip.content_id = item.content_id AND mip.provider IN ('tmdb', 'imdb', 'tvdb')
			UNION SELECT s.provider, s.provider_id
			      FROM stale_media_ids s
			      WHERE s.content_id = item.content_id AND s.provider IN ('tmdb', 'imdb', 'tvdb')
		) v
		WHERE coalesce(v.provider_id, '') <> ''
		ORDER BY v.provider, v.provider_id`, contentIDs)
	if err != nil {
		return nil, fmt.Errorf("reading item provider aliases: %w", err)
	}
	defer rows.Close()
	var aliases []ProviderAlias
	for rows.Next() {
		var alias ProviderAlias
		if err := rows.Scan(&alias.MediaType, &alias.Provider, &alias.ProviderID); err != nil {
			return nil, fmt.Errorf("scanning item provider alias: %w", err)
		}
		aliases = append(aliases, alias)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating item provider aliases: %w", err)
	}
	return aliases, nil
}
