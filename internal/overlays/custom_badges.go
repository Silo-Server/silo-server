package overlays

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

type badgeQueryPlan struct {
	itemOverlayIDs     []int64
	collectionIDs      []string
	slugByOverlayID    map[int64]string
	collectionOverlays map[string][]cachedDef
	orderByBadgeID     map[string]int
}

func planBadgeLookup(defs []cachedDef, access AccessScope) badgeQueryPlan {
	plan := badgeQueryPlan{
		slugByOverlayID:    make(map[int64]string, len(defs)),
		collectionOverlays: make(map[string][]cachedDef),
		orderByBadgeID:     make(map[string]int, len(defs)),
	}
	for idx, d := range defs {
		plan.orderByBadgeID[CustomOverlayID(d.slug)] = idx
		switch d.source {
		case SourceItems:
			plan.itemOverlayIDs = append(plan.itemOverlayIDs, d.id)
			plan.slugByOverlayID[d.id] = d.slug
		case SourceCollection:
			if d.collectionIsStored && d.collectionID != "" && collectionAllowedForAccess(d.collectionLibIDs, access) {
				if _, seen := plan.collectionOverlays[d.collectionID]; !seen {
					plan.collectionIDs = append(plan.collectionIDs, d.collectionID)
				}
				plan.collectionOverlays[d.collectionID] = append(plan.collectionOverlays[d.collectionID], d)
			}
		}
	}
	return plan
}

// ListBadgesForItems returns the custom overlay badges attached to contentIDs
// in one batched composite-index query covering explicit-item and collection
// overlays. Returns nil without hitting the database when none apply.
func (s *CustomStore) ListBadgesForItems(ctx context.Context, contentIDs []string, access AccessScope) (map[string][]CardBadge, error) {
	if s == nil || s.pool == nil || len(contentIDs) == 0 {
		return nil, nil
	}
	defs, err := s.loadCachedDefs(ctx)
	if err != nil || len(defs) == 0 {
		return nil, err
	}
	plan := planBadgeLookup(defs, access)
	if len(plan.itemOverlayIDs) == 0 && len(plan.collectionIDs) == 0 {
		return nil, nil
	}

	result, err := s.fetchCardBadges(ctx, dedupeStrings(contentIDs), plan, access)
	if err != nil {
		return nil, err
	}
	for cid, badges := range result {
		if len(badges) > 1 {
			slices.SortFunc(badges, func(a, b CardBadge) int {
				return plan.orderByBadgeID[a.ID] - plan.orderByBadgeID[b.ID]
			})
			result[cid] = badges
		}
	}
	return result, nil
}

// fetchCardBadges hits the composite (overlay_id, content_id) / (content_id, overlay_id)
// indexes on custom_overlay_items and library_collection_items without joining
// custom_overlays on every card-list request.
func (s *CustomStore) fetchCardBadges(ctx context.Context, contentIDs []string, plan badgeQueryPlan, access AccessScope) (map[string][]CardBadge, error) {
	query, args := buildCardBadgesSQL(contentIDs, plan.itemOverlayIDs, plan.collectionIDs, access)
	rows, err := s.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	result := make(map[string][]CardBadge, len(contentIDs))
	for rows.Next() {
		var overlayID int64
		var collectionID, contentID string
		var value *string
		var rank, sourceRank, position *int
		if err := rows.Scan(&overlayID, &collectionID, &contentID, &value, &rank, &sourceRank, &position); err != nil {
			return nil, fmt.Errorf("scanning card custom overlay: %w", err)
		}
		if overlayID > 0 {
			if slug, ok := plan.slugByOverlayID[overlayID]; ok {
				badge := CardBadge{ID: CustomOverlayID(slug), Rank: rank}
				if value != nil {
					badge.Value = *value
				}
				result[contentID] = append(result[contentID], badge)
			}
			continue
		}
		appendCollectionBadges(result, contentID, plan.collectionOverlays[collectionID], sourceRank, position, access.NarrowsCatalog)
	}
	return result, rows.Err()
}

func appendCollectionBadges(result map[string][]CardBadge, contentID string, defs []cachedDef, sourceRank, position *int, narrowsCatalog bool) {
	for _, d := range defs {
		badge := CardBadge{ID: CustomOverlayID(d.slug)}
		if d.labelMode == LabelModeRank {
			if sourceRank != nil && *sourceRank > 0 {
				r := *sourceRank
				badge.Rank = &r
			} else if !narrowsCatalog && position != nil {
				r := *position + 1
				badge.Rank = &r
			}
		}
		result[contentID] = append(result[contentID], badge)
	}
}

func buildCardBadgesSQL(contentIDs []string, itemOverlayIDs []int64, collectionIDs []string, access AccessScope) (string, []any) {
	if itemOverlayIDs == nil {
		itemOverlayIDs = []int64{}
	}
	if collectionIDs == nil {
		collectionIDs = []string{}
	}
	disabledLibs := access.DisabledLibraryIDs
	if disabledLibs == nil {
		disabledLibs = []int{}
	}
	var allowedLibs []int
	if access.HasAllowedLibraries {
		allowedLibs = access.AllowedLibraryIDs
		if allowedLibs == nil {
			allowedLibs = []int{}
		}
	}
	return `
		SELECT i.overlay_id, ''::text, i.content_id, i.value, i.rank, NULL::int, NULL::int
		FROM custom_overlay_items i
		WHERE i.content_id = ANY($1::text[])
		  AND i.overlay_id = ANY($2::bigint[])
		UNION ALL
		SELECT 0::bigint, ci.collection_id, ci.media_item_id, NULL::text, NULL::int, ci.source_rank, ci.position
		FROM library_collection_items ci
		JOIN library_collections lc ON lc.id = ci.collection_id AND lc.visibility = 'visible'
		WHERE ci.collection_id = ANY($3::text[])
		  AND ci.media_item_id = ANY($1::text[])
		  AND (
		      NOT $4::bool
		      OR (
		          CASE
		            WHEN EXISTS (SELECT 1 FROM library_collection_libraries lcl WHERE lcl.collection_id = lc.id)
		              THEN EXISTS (
		                  SELECT 1 FROM library_collection_libraries lcl
		                  WHERE lcl.collection_id = lc.id
		                    AND NOT (lcl.library_id = ANY($5::int[]))
		                    AND ($6::int[] IS NULL OR lcl.library_id = ANY($6::int[]))
		              )
		            ELSE lc.library_id IS NOT NULL AND lc.library_id > 0
		                 AND NOT (lc.library_id = ANY($5::int[]))
		                 AND ($6::int[] IS NULL OR lc.library_id = ANY($6::int[]))
		          END
		      )
		  )
	`, []any{contentIDs, itemOverlayIDs, collectionIDs, access.HasAllowedLibraries || len(access.DisabledLibraryIDs) > 0, disabledLibs, allowedLibs}
}

func (s *CustomStore) loadCachedDefs(ctx context.Context) ([]cachedDef, error) {
	now := time.Now()
	s.cacheMu.RLock()
	if s.snap.ok && now.Sub(s.snap.at) < defCacheTTL {
		defs := s.snap.defs
		s.cacheMu.RUnlock()
		return defs, nil
	}
	gen := s.cacheGen
	s.cacheMu.RUnlock()

	rows, err := s.pool.Query(ctx, `
		SELECT o.id, o.slug, o.source, COALESCE(o.collection_id, ''), o.label_mode,
		       COALESCE(lc.collection_type, ''),
		       COALESCE(lc.visibility, ''),
		       CASE
		         WHEN o.collection_id IS NULL THEN ARRAY[]::int[]
		         WHEN EXISTS (SELECT 1 FROM library_collection_libraries lcl WHERE lcl.collection_id = o.collection_id)
		           THEN ARRAY(SELECT lcl.library_id FROM library_collection_libraries lcl WHERE lcl.collection_id = o.collection_id ORDER BY lcl.library_id)
		         WHEN lc.library_id IS NOT NULL AND lc.library_id > 0 THEN ARRAY[lc.library_id]
		         ELSE ARRAY[]::int[]
		       END
		FROM custom_overlays o
		LEFT JOIN library_collections lc ON lc.id = o.collection_id
		ORDER BY o.sort_order ASC, o.id ASC
	`)
	if err != nil {
		return nil, fmt.Errorf("loading custom overlay registry: %w", err)
	}
	defer rows.Close()

	defs, err := s.scanCachedDefs(rows)
	if err != nil {
		return nil, err
	}
	s.cacheMu.Lock()
	if s.cacheGen == gen {
		s.snap = defSnapshot{defs: defs, at: now, ok: true}
	}
	s.cacheMu.Unlock()
	return defs, nil
}

func (s *CustomStore) scanCachedDefs(rows pgx.Rows) ([]cachedDef, error) {
	defs := make([]cachedDef, 0, 8)
	for rows.Next() {
		var d cachedDef
		var colType, colVisibility string
		if err := rows.Scan(
			&d.id, &d.slug, &d.source, &d.collectionID, &d.labelMode,
			&colType, &colVisibility, &d.collectionLibIDs,
		); err != nil {
			return nil, fmt.Errorf("scanning custom overlay registry: %w", err)
		}
		if d.source == SourceCollection {
			d.collectionIsStored = colVisibility == "visible" && colType != "" && !strings.EqualFold(strings.TrimSpace(colType), "smart")
		}
		defs = append(defs, d)
	}
	return defs, rows.Err()
}

// collectionAllowedForAccess mirrors CanAccessLibraryCollection: at least one
// placement library must be enabled and in the viewer's allowed set.
func collectionAllowedForAccess(placementLibs []int, access AccessScope) bool {
	if len(placementLibs) == 0 {
		return !access.HasAllowedLibraries && len(access.DisabledLibraryIDs) == 0
	}
	for _, libID := range placementLibs {
		if !slices.Contains(access.DisabledLibraryIDs, libID) && (!access.HasAllowedLibraries || slices.Contains(access.AllowedLibraryIDs, libID)) {
			return true
		}
	}
	return false
}
