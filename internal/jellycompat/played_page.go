package jellycompat

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/database"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// loadPlayedPage serves a page of the watched list, and its total when the
// client wants one, from one statement that skips and counts only titles the
// viewer can see. ok is false when progress is not in the catalog database, as
// with the per-user SQLite store, and loadProgressPage walks the list instead.
func (h *ItemsHandler) loadPlayedPage(ctx context.Context, session *Session, query itemsQuery, typeSet map[string]bool, libraryID *int) (dtos []baseItemDTO, total int, ok bool, err error) {
	ids, total, ok, err := h.visiblePlayedIDs(ctx, session, query, typeSet, libraryID)
	if !ok || err != nil {
		return nil, 0, false, err
	}
	page := make([]progressHydratedItem, 0, len(ids))
	for batch := range slices.Chunk(ids, compatBrowseMaxLimit) {
		progress, err := h.userData.ListProgressByMediaItems(ctx, session, batch)
		if err != nil {
			return nil, 0, false, err
		}
		entries := make([]upstreamProgress, 0, len(batch))
		for _, id := range batch {
			// A title marked unwatched since the list was read is left out.
			if entry := progress[id]; entry != nil && entry.Completed {
				entries = append(entries, *entry)
			}
		}
		hydrated, err := h.hydrateProgressItems(ctx, session, entries, query.requestedFields, libraryID)
		if err != nil {
			return nil, 0, false, err
		}
		page = append(page, hydrated...)
	}
	return h.finishProgressPage(ctx, session, page, query, libraryID), total, true, nil
}

// visiblePlayedIDs returns the page of watched titles query asks for, in its
// order, and how many the viewer can see in all when query wants the total.
//
// A row counts when hydrateProgressItems would keep it for typeSet: a
// media_items row the viewer can see decides by its type, and only without one
// does a visible episode count. The access conditions are the batch loaders'
// own (applyCompatAccess).
//
// played is sorted before visibility is checked, so a page without a total
// checks only the titles up to its end. With a total, visible is read twice,
// which makes PostgreSQL compute it once and keep it. Both lookups are by
// primary key and return one row at most; written as EXISTS, PostgreSQL may
// answer the episode one by hashing every episode the viewer can see.
func (h *ItemsHandler) visiblePlayedIDs(ctx context.Context, session *Session, query itemsQuery, typeSet map[string]bool, libraryID *int) (ids []string, total int, ok bool, err error) {
	pool := h.compatPool()
	if pool == nil || h.storeProvider == nil {
		return nil, 0, false, nil
	}
	store, err := h.storeProvider.ForUser(ctx, session.StreamAppUserID)
	if err != nil {
		return nil, 0, false, fmt.Errorf("open user store: %w", err)
	}
	source, ok := store.(userstore.CatalogProgressRelationStore)
	if !ok {
		return nil, 0, false, nil
	}
	relation, args, ok := source.CatalogProgressRelation(pool, session.StreamAppUserID, session.ProfileID, 1)
	if !ok {
		return nil, 0, false, nil
	}

	access := h.resolveAccessFilter(ctx, session)
	argIdx := len(args) + 1
	itemConditions := []string{"mi.content_id = played.media_item_id"}
	if !applyCompatAccess("mi", catalog.ItemRead{ByKey: true}, access, libraryID, &itemConditions, &args, &argIdx) {
		return nil, 0, true, nil
	}
	itemMatch, episodeMatch := "TRUE", "NULL"
	if len(typeSet) > 0 {
		itemMatch = fmt.Sprintf("lower(mi.type) = ANY($%d)", argIdx)
		args = append(args, sortedTypeSet(typeSet))
		argIdx++
	}
	if len(typeSet) == 0 || typeSet[compatEpisodeType] {
		episodeConditions := []string{"e.content_id = played.media_item_id"}
		applyCompatAccess("si", catalog.ItemRead{ByKey: true, Types: []string{"series"}}, access, libraryID, &episodeConditions, &args, &argIdx)
		episodeMatch = "(SELECT TRUE FROM episodes e JOIN media_items si ON si.content_id = e.series_id WHERE " +
			strings.Join(episodeConditions, " AND ") + ")"
	}

	// The orders of ListJellycompatPlayedByDate and ListProgress.
	orderBy := "written_at DESC, media_item_id"
	if query.sortByKey == sortKeyDatePlayed {
		orderBy = "event_at DESC, media_item_id DESC"
		if query.order == sortOrderAscending {
			orderBy = "event_at, media_item_id"
		}
	}
	totalSQL := "0"
	if query.enableTotalRecordCount {
		totalSQL = "(SELECT count(*) FROM visible)"
	}
	args = append(args, query.limit, query.startIndex)
	statement := fmt.Sprintf(`
		WITH played AS (
			SELECT media_item_id, event_at, written_at
			FROM %[1]s progress
			WHERE completed
			ORDER BY %[2]s
		), visible AS (
			SELECT media_item_id, event_at, written_at
			FROM played
			WHERE COALESCE((SELECT %[3]s FROM media_items mi WHERE %[4]s), %[5]s, FALSE)
		)
		SELECT ARRAY(SELECT media_item_id FROM visible ORDER BY %[2]s LIMIT $%[6]d OFFSET $%[7]d), %[8]s`,
		relation, orderBy, itemMatch, strings.Join(itemConditions, " AND "), episodeMatch, argIdx, argIdx+1, totalSQL)
	// One plan for every profile would be wrong for most: they hold from none
	// to hundreds of thousands of rows.
	if err := pool.QueryRow(ctx, statement, database.PlanPerRunArgs(pool, args)...).Scan(&ids, &total); err != nil {
		return nil, 0, false, fmt.Errorf("list visible played titles: %w", err)
	}
	return ids, total, true, nil
}
