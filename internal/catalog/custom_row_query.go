package catalog

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/ratingsources"
)

// CustomRowQuery is the query a custom filter or genre row runs, for the row
// on a page and for its See all page alike, so the two list the same titles in
// the same order.
//
// A row whose stored sort is shown runs as stored. A stored sort by a rating
// clients are not shown is no sort: the row lists by date added, newest first.
// A query with an own limit keeps the titles that sort and limit select,
// through the membership subquery smart collections use, so the rating the
// administrator hides still picks the members and only their order changes.
// The listing keeps the row's libraries, so date added reads the date each
// title entered them, as it does for a row with no limit.
type CustomRowQuery struct {
	// Def is what the row runs. When SourceWhere holds the membership, Def
	// carries only the listing's sort and the row's libraries.
	Def QueryDefinition
	// Scope is the media scope the executor reads when SourceWhere holds the
	// membership.
	Scope string
	// SourceWhere and SourceArgs are the executor's source predicate: the
	// members the row's own sort and limit select. Both are empty when Def
	// alone selects the members.
	SourceWhere string
	SourceArgs  []any
}

// planCustomRowQuery decides what a custom row runs under the rating sources
// sel shows, for the viewer access describes. def is the row's query with the
// row's library scope applied.
func planCustomRowQuery(sel ratingsources.Selection, def QueryDefinition, access AccessFilter) (CustomRowQuery, error) {
	if !HiddenRatingSort(sel, NormalizeQuerySort(def.Sort).Field) {
		return CustomRowQuery{Def: def}, nil
	}
	if def.Limit == nil || *def.Limit <= 0 {
		// Without an own limit the members do not depend on the sort.
		def.Sort = ratingFallbackSort()
		return CustomRowQuery{Def: def}, nil
	}
	predicate, args, err := collectionDefinitionPredicate(newScopeQueryExecutor(nil, def.MediaScope, nil), def, access)
	if err != nil {
		return CustomRowQuery{}, fmt.Errorf("planning custom row membership: %w", err)
	}
	return CustomRowQuery{
		Def:         QueryDefinition{Sort: ratingFallbackSort(), LibraryIDs: def.LibraryIDs},
		Scope:       def.MediaScope,
		SourceWhere: predicate,
		SourceArgs:  args,
	}, nil
}

// HasSource reports whether the row's members come from a membership
// predicate rather than from Def alone.
func (q CustomRowQuery) HasSource() bool { return q.SourceWhere != "" }

// Executor returns an executor over the row's media scope that reads the row's
// membership predicate. It is meant for a plan that HasSource.
func (q CustomRowQuery) Executor(pool *pgxpool.Pool, snapshot *time.Time) *QueryExecutor {
	executor := newScopeQueryExecutor(pool, q.Scope, snapshot)
	executor.SourceWhere, executor.SourceArgs = q.SourceWhere, q.SourceArgs
	return executor
}

// CustomRowItems lists up to limit titles of a custom filter or genre row for
// its rail, the first cards of the row's See all page, and reports whether the
// row holds more. def is the row's query with the row's library scope applied.
func CustomRowItems(ctx context.Context, pool *pgxpool.Pool, sel ratingsources.Selection, def QueryDefinition, access AccessFilter, limit int) ([]*models.MediaItem, bool, error) {
	plan, err := planCustomRowQuery(sel, def, access)
	if err != nil {
		return nil, false, err
	}
	executor := &QueryExecutor{Pool: pool}
	if plan.HasSource() {
		executor = plan.Executor(pool, nil)
	} else if limit > 0 {
		// The rail's size is the query's limit, as it is for a row with a
		// shown sort.
		size := limit
		plan.Def.Limit = &size
	}
	items, _, hasMore, err := executor.PreviewPage(ctx, plan.Def, access, limit, 0, false)
	if err != nil {
		return nil, false, err
	}
	return items, hasMore, nil
}
