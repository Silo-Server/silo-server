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
// The progress lookup is fenced with OFFSET 0 so that, under the generic plan
// pgx's cached statement switches to, the planner cannot read the profile's
// whole completed history once and rescan it for every episode. Without the
// planner's extended statistics that rescan takes seconds for a long history.
// completed IS TRUE (the column is NOT NULL, so the rows match) keeps the
// lookup off the partial index idx_uwp_profile_completed_cursor, which cannot
// seek the episode.
//
// Inside the fence the hidden-play lookup is priced for a single run, and as
// plain equality it scans a user_history_hidden_items of a page or so whole,
// once per completed episode. It takes the first row at or after the key in
// primary-key order instead and checks that it is the key: with LIMIT 1 the
// planner walks the primary key unless the table is nearly empty. any_hidden
// runs once per statement and skips the lookup for a profile that hid nothing.
const watchlistVisibleSeriesPredicate = `(mi.type <> 'series' OR NOT EXISTS (
 SELECT 1 FROM episodes ep WHERE ep.series_id=mi.content_id
 AND EXISTS (SELECT 1 FROM episode_libraries el WHERE el.episode_id=ep.content_id)
) OR EXISTS (
 SELECT 1 FROM episodes ep WHERE ep.series_id=mi.content_id
 AND EXISTS (SELECT 1 FROM episode_libraries el WHERE el.episode_id=ep.content_id)
 AND NOT EXISTS (SELECT 1 FROM user_watch_progress progress WHERE progress.user_id=$1 AND progress.profile_id=$2 AND progress.media_item_id=ep.content_id AND progress.completed IS TRUE
 AND (NOT EXISTS (SELECT 1 FROM user_history_hidden_items any_hidden WHERE any_hidden.user_id=$1 AND any_hidden.profile_id=$2)
  OR (SELECT (hidden.user_id, hidden.profile_id, hidden.media_item_id) = ($1, $2, progress.media_item_id) AND progress.updated_at <= hidden.hidden_before
   FROM user_history_hidden_items hidden WHERE (hidden.user_id, hidden.profile_id, hidden.media_item_id) >= ($1, $2, progress.media_item_id)
   ORDER BY hidden.user_id, hidden.profile_id, hidden.media_item_id LIMIT 1) IS NOT TRUE)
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
