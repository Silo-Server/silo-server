package catalog

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// resolvePersonalCursor keeps source membership in PostgreSQL so page size,
// rather than the size of a profile's lists, bounds application memory.
func (r *CatalogResolver) resolvePersonalCursor(ctx context.Context, req CatalogRequest, access AccessFilter) (*CatalogResult, error) {
	store, err := r.catalogStoreForAccess(ctx, access)
	if err != nil {
		return nil, err
	}
	if !userstore.HasCatalogSQLState(store) {
		return nil, ErrCatalogStorageUnsupported
	}
	if req.Source == CatalogSourceFavorites || req.Source == CatalogSourceWatchlist {
		req = r.resolvePersonalSourceEffectiveSort(ctx, req, access)
	}
	snapshot := time.Now().UTC()
	if req.SnapshotAt != nil {
		snapshot = *req.SnapshotAt
	}
	executor := r.queryExecutorForScope(req.Query.MediaScope, &snapshot)
	executor.SourceArgs = []any{access.UserID, access.ProfileID}
	switch req.Source {
	case CatalogSourceFavorites, CatalogSourceWatchlist:
		table := "user_favorites"
		if req.Source == CatalogSourceWatchlist {
			table = "user_watchlist"
		}
		const member = "personal_source.user_id=$1 AND personal_source.profile_id=$2 AND personal_source.media_item_id=mi.content_id"
		if req.UseSourceOrder || req.Query.Sort.Field == defaultSortField {
			// Join each member's row and order by its added_at. A correlated
			// added_at subquery per member can read the whole list each time
			// once pgx's cached statement switches to a generic plan. TRUE lets
			// the watchlist predicate and collection search AND onto it.
			executor.SourceWhere = cursorTruePredicate
			executor.SourceJoin = "JOIN " + table + " personal_source ON " + member
			descending := req.Query.Sort.Order != querySortAsc
			order := personalSourceOrder("personal_source.added_at", descending)
			// added_at is NOT NULL. Ordering NULLs where the list's
			// (user_id, profile_id, added_at DESC) index keeps them lets that
			// index supply the page order, so a page reads about its own rows
			// and a continuation starts at the cursor.
			order[0].notNull = true
			order[0].nullsLast = !descending
			executor.SourceOrder = order
		} else {
			executor.SourceWhere = "EXISTS (SELECT 1 FROM " + table + " personal_source WHERE " + member + ")"
		}
		if req.Source == CatalogSourceWatchlist {
			hideWatched, err := store.RemoveWatchedFromWatchlist(ctx, access.ProfileID)
			if err != nil {
				return nil, err
			}
			if hideWatched {
				executor.SourceWhere += " AND " + watchlistVisibleSeriesPredicate
			}
		}
	case CatalogSourceHistory:
		applyHistoryCursorSource(executor, req, access, snapshot)
	default:
		return nil, fmt.Errorf("%w: unsupported personal source", ErrInvalidCatalogRequest)
	}
	result, err := resolvePersonalExecutorCursor(ctx, executor, req, access, snapshot)
	if err == nil && (req.Source == CatalogSourceFavorites || req.Source == CatalogSourceWatchlist) {
		result.EffectiveSort = req.Query.Sort
		result.EffectiveSortResolved = true
	}
	return result, err
}

// applyHistoryCursorSource projects the profile's watch history once and joins
// it, rather than re-running it per candidate row.
func applyHistoryCursorSource(executor *QueryExecutor, req CatalogRequest, access AccessFilter, snapshot time.Time) {
	executor.historySource = true
	executor.SourceCTE, executor.SourceArgs = historyCursorProjection(access, &snapshot, req.Query.MediaScope, 0)
	executor.SourceWhere = ""
	executor.SourceJoin = "JOIN " + historyCursorCTE + " " + historyCursorAlias + " ON " + historyCursorAlias + ".display_id = mi.content_id"
	if req.UseSourceOrder || req.Query.Sort.Field == historyDateViewedSort {
		executor.SourceOrder = personalSourceOrder(historyCursorAlias+".watched_at", !historyDateViewedAscending(req))
	}
}

func historyCursorProjection(access AccessFilter, snapshot *time.Time, scope string, playLimit int) (string, []any) {
	if isEpisodeCatalogScope(scope) {
		// An episode card and its parent have separate access checks.
		base, args := buildHistoryDisplayBaseQuery(access, snapshot, true, playLimit)
		return historyCursorCTE + " AS (" + base + ")", args
	}
	plays, args := historyPlaysQuery(access, snapshot, playLimit)
	return historyTitleCursorCTE(plays), args
}

// Available episodes and completion match WatchlistVisibility: a series with
// no available episodes remains visible, and a newly available unwatched
// episode makes a previously completed series visible again.
//
// The progress probe must stay one primary-key lookup per episode under the
// generic plan that pgx's cached statement switches to. completed IS TRUE (the
// column is NOT NULL, so the rows match) keeps it off the partial index
// idx_uwp_profile_completed_cursor, which cannot seek the episode, and the
// OFFSET 0 fence stops the planner from reading the profile's whole completed
// history once and rescanning it for every episode.
//
// Inside the fence, the planner prices the hidden-play check for a single run
// and scans a small user_history_hidden_items whole, once per completed
// episode. A profile's hidden plays are therefore read once per statement into
// a map from item to hidden_before. Building it takes time for each play, so
// past 1000, where the table is large enough for the planner to use its
// primary key, each completed episode is looked up instead.
const watchlistVisibleSeriesPredicate = `(mi.type <> 'series' OR NOT EXISTS (
 SELECT 1 FROM episodes ep WHERE ep.series_id=mi.content_id
 AND EXISTS (SELECT 1 FROM episode_libraries el WHERE el.episode_id=ep.content_id)
) OR EXISTS (
 SELECT 1 FROM episodes ep WHERE ep.series_id=mi.content_id
 AND EXISTS (SELECT 1 FROM episode_libraries el WHERE el.episode_id=ep.content_id)
 AND NOT EXISTS (SELECT 1 FROM user_watch_progress progress WHERE progress.user_id=$1 AND progress.profile_id=$2 AND progress.media_item_id=ep.content_id AND progress.completed IS TRUE
 AND CASE WHEN (SELECT count(*) FROM (SELECT 1 FROM user_history_hidden_items WHERE user_id=$1 AND profile_id=$2 LIMIT 1001) few) <= 1000
  THEN (progress.updated_at <= ((SELECT jsonb_object_agg(mine.media_item_id, mine.hidden_before) FROM user_history_hidden_items mine WHERE mine.user_id=$1 AND mine.profile_id=$2) ->> progress.media_item_id)::timestamptz) IS NOT TRUE
  ELSE NOT EXISTS (SELECT 1 FROM user_history_hidden_items hidden WHERE hidden.user_id=progress.user_id AND hidden.profile_id=progress.profile_id AND hidden.media_item_id=progress.media_item_id AND progress.updated_at <= hidden.hidden_before) END
 OFFSET 0)
))`

// historyCursorCTE and historyCursorAlias name the projected history relation
// on the keyset path. They are internal SQL identifiers, never user input.
const (
	historyCursorCTE   = "history_display"
	historyCursorAlias = "history_source"
)

func personalSourceOrder(timestamp string, descending bool) []queryCursorTerm {
	return []queryCursorTerm{
		{expression: timestamp, kind: cursorKindTimestamp, descending: descending, nullsLast: true},
		{expression: cursorContentIDExpression, kind: cursorKindText, nullsLast: true},
	}
}

func (r *CatalogResolver) resolvePersonCursor(ctx context.Context, req CatalogRequest, access AccessFilter) (*CatalogResult, error) {
	if err := r.requireQueryStore(ctx, req.Query, access); err != nil {
		return nil, err
	}
	snapshot := time.Now().UTC()
	if req.SnapshotAt != nil {
		snapshot = *req.SnapshotAt
	}
	executor := r.queryExecutorForScope(req.Query.MediaScope, &snapshot)
	executor.SourceWhere = "EXISTS (SELECT 1 FROM item_people person_source WHERE person_source.person_id=$1 AND person_source.content_id=mi.content_id)"
	executor.SourceArgs = []any{req.PersonID}
	return resolvePersonalExecutorCursor(ctx, executor, req, access, snapshot)
}

func resolvePersonalExecutorCursor(ctx context.Context, executor *QueryExecutor, req CatalogRequest, access AccessFilter, snapshot time.Time) (*CatalogResult, error) {
	executor.GroupByWork = req.GroupByWork
	applyCollectionSearchPredicate(executor, req.SearchQuery)
	access.NamePrefix = strings.TrimSpace(req.NamePrefix)
	after := req.After
	if after != nil && len(after.Keys) == 0 {
		after = nil
	}
	if req.Seek != nil {
		var err error
		after, err = executor.SeekCursor(ctx, req.Query, access, *req.Seek)
		if errors.Is(err, pgx.ErrNoRows) {
			return &CatalogResult{Items: []*models.MediaItem{}, SnapshotAt: snapshot}, nil
		}
		if err != nil {
			return nil, err
		}
	}
	page, err := executor.PreviewCursorPage(ctx, req.Query, access, req.Limit, after, !req.SkipTotal)
	if err != nil {
		return nil, err
	}
	return &CatalogResult{Items: page.Items, Total: page.Total, TotalExact: page.TotalExact, HasMore: page.HasMore, Next: page.Next, SnapshotAt: snapshot}, nil
}
