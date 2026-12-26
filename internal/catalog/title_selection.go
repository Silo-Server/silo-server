package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
)

// ErrTitleSelectionSource means a title selection names a library collection
// it cannot draw titles from. The error says which and why.
var ErrTitleSelectionSource = errors.New("catalog: title selection source")

// TitleSelection picks the titles of its sources, or every title when it
// names none, narrowed by Filter. Server channels leave Access unrestricted.
type TitleSelection struct {
	// Types are the media_items types kept: movie, series, or both.
	Types []string
	// ContentIDs are titles named one by one.
	ContentIDs []string
	// CollectionIDs are unscoped server sources. A manual or synced
	// collection gives its stored members; a smart collection the titles its
	// definition matches now, under its own limit and sort.
	CollectionIDs []string
	// Collections are sources already resolved for a viewer. Access applies
	// both to their Smart queries (before their limits) and to the final set.
	Collections []TitleCollection
	Access      AccessFilter
	// CollectionSource overrides the executor's source predicate inside
	// Smart collections when the caller narrows the final selection further.
	CollectionSource *QueryExecutor
	// SourcesAll keeps only the titles every source holds. Otherwise a title
	// of any source is kept.
	SourcesAll bool
	// Filter narrows the titles with the shared rule language. Its sort and
	// limit are not read. Nil narrows nothing.
	Filter *QueryDefinition
}

// TitleCollection names a stored library membership, a Smart definition,
// or a personal collection's explicit members. An empty set selects nothing.
type TitleCollection struct {
	StoredCollectionID string
	Smart              *QueryDefinition
	Members            []string
}

// How a selection's predicates are joined, and the match that keeps a title
// only when every group does.
const (
	sqlAnd     = " AND "
	sqlOr      = " OR "
	matchEvery = "all"
)

// selectionCollection is what a selection reads of a collection it names.
type selectionCollection struct {
	ID         string
	Type       string
	Definition []byte
}

// SelectTitleIDs returns the content ids sel picks, the titles the catalog
// has had longest first (created_at, then content_id), at most limit of
// them. It reads through db, the pool or a transaction, in two statements:
// the named collections' kinds, then the titles.
func (e *QueryExecutor) SelectTitleIDs(ctx context.Context, db RowQuerier, sel TitleSelection, limit int) ([]string, error) {
	with, from, where, args, err := e.titleSelectionSQL(ctx, db, sel)
	if err != nil || where == "" {
		return nil, err
	}
	args = append(args, limit)
	rows, _ := db.Query(ctx, fmt.Sprintf("%sSELECT mi.content_id %s %s ORDER BY mi.created_at, mi.content_id LIMIT $%d", with, from, where, len(args)), args...)
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("select title ids: %w", err)
	}
	return ids, nil
}

// CountTitles answers how many movies and how many series sel picks, without
// reading them.
func (e *QueryExecutor) CountTitles(ctx context.Context, db RowQuerier, sel TitleSelection) (movies, series int, err error) {
	with, from, where, args, err := e.titleSelectionSQL(ctx, db, sel)
	if err != nil || where == "" {
		return 0, 0, err
	}
	rows, _ := db.Query(ctx, with+"SELECT mi.type, count(*)::int "+from+" "+where+" GROUP BY mi.type", args...)
	type count struct {
		Type string
		N    int
	}
	counts, err := pgx.CollectRows(rows, pgx.RowToStructByPos[count])
	if err != nil {
		return 0, 0, fmt.Errorf("count titles: %w", err)
	}
	for _, c := range counts {
		if c.Type == playableTypeMovie {
			movies = c.N
		} else {
			series += c.N
		}
	}
	return movies, series, nil
}

// titleSelectionSQL renders sel as the parts of a statement over media_items
// mi. An empty where means the selection picks nothing and no statement is
// needed.
func (e *QueryExecutor) titleSelectionSQL(ctx context.Context, db RowQuerier, sel TitleSelection) (with, from, where string, args []any, err error) {
	if len(sel.Types) == 0 {
		return "", "", "", nil, nil
	}
	collections, err := selectionCollections(ctx, db, sel.CollectionIDs)
	if err != nil {
		return "", "", "", nil, err
	}
	var (
		sources    []string
		sourceArgs []any
	)
	// add appends a predicate numbered from $1 with its arguments.
	add := func(predicate string, predicateArgs ...any) {
		sources = append(sources, rebindSQLPlaceholders(predicate, len(sourceArgs)))
		sourceArgs = append(sourceArgs, predicateArgs...)
	}
	if len(sel.ContentIDs) > 0 {
		if sel.SourcesAll && len(sel.ContentIDs) > 1 {
			// No title is two titles.
			return "", "", "", nil, nil
		}
		add("mi.content_id = ANY($1::text[])", sel.ContentIDs)
	}
	filterFiles := sel.Access.AllowedLibraryIDs != nil || len(sel.Access.DisabledLibraryIDs) != 0 || sel.Access.MaxPlaybackQuality != ""
	const storedMember = "mi.content_id IN (SELECT media_item_id FROM library_collection_items WHERE collection_id = $1)"
	for _, id := range sel.CollectionIDs {
		collection, ok := collections[id]
		if !ok {
			// A collection that is gone holds nothing.
			add("FALSE")
			continue
		}
		if !IsLiveQueryType(collection.Type) {
			add(storedMember, id)
			continue
		}
		var def QueryDefinition
		if err := json.Unmarshal(collection.Definition, &def); err != nil {
			return "", "", "", nil, fmt.Errorf("%w: collection %s has a definition that does not read", ErrTitleSelectionSource, id)
		}
		def = ApplySmartCollectionItemLimit(def.Normalize())
		if def.IsPersonalized() || isEpisodeCatalogScope(def.MediaScope) {
			// It asks what a viewer watched or marked, and a selection has
			// no viewer; or it collects episodes, not titles. Either way it
			// holds no title here. A caller that wants to say so refuses
			// such a collection before it stores the selection.
			add("FALSE")
			continue
		}
		predicate, predicateArgs, err := collectionDefinitionPredicate(&QueryExecutor{Scope: def.MediaScope}, def, AccessFilter{})
		if err != nil {
			return "", "", "", nil, fmt.Errorf("%w: collection %s: %w", ErrTitleSelectionSource, id, err)
		}
		add(predicate, predicateArgs...)
	}
	for _, c := range sel.Collections {
		switch {
		case c.StoredCollectionID != "":
			add(storedMember, c.StoredCollectionID)
		case c.Smart != nil:
			// A title with no eligible file must not take a place in a
			// limited collection before the viewer's file check runs.
			eligible := e
			if sel.CollectionSource != nil {
				eligible = sel.CollectionSource
			}
			executor := &QueryExecutor{Scope: c.Smart.MediaScope, filterFiles: filterFiles,
				SourceWhere: eligible.SourceWhere, SourceArgs: eligible.SourceArgs}
			predicate, predicateArgs, err := collectionDefinitionPredicate(executor, *c.Smart, sel.Access)
			if err != nil {
				return "", "", "", nil, fmt.Errorf("%w: %w", ErrTitleSelectionSource, err)
			}
			add(predicate, predicateArgs...)
		default:
			add("mi.content_id = ANY($1::text[])", c.Members)
		}
	}
	source := "mi.type = ANY($1::text[])"
	args = []any{sel.Types}
	if len(sources) > 0 {
		joiner := sqlOr
		if sel.SourcesAll {
			joiner = sqlAnd
		}
		source += sqlAnd + "(" + rebindSQLPlaceholders(strings.Join(sources, joiner), len(args)) + ")"
		args = append(args, sourceArgs...)
	}
	if e.SourceWhere != "" {
		source += sqlAnd + "(" + rebindSQLPlaceholders(e.SourceWhere, len(args)) + ")"
		args = append(args, e.SourceArgs...)
	}

	def := QueryDefinition{Match: matchEvery}
	if sel.Filter != nil {
		def = *sel.Filter
	}
	def.Sort, def.Limit, def.MediaScope = QuerySort{}, nil, MediaScopeVideo
	executor := &QueryExecutor{SourceWhere: source, SourceArgs: args, filterFiles: filterFiles}
	plan, err := executor.buildPreviewPagePlan(def, sel.Access, 1, 0)
	if err != nil {
		return "", "", "", nil, err
	}
	if len(plan.ctes) > 0 {
		with = "WITH " + strings.Join(plan.ctes, ",\n") + "\n"
	}
	// The plan's sort arguments are not bound: the titles are listed in the
	// catalog's own order, and only the plan's ORDER BY reads them.
	return with, plan.fromClauseCount, plan.whereClause, append(append([]any{}, plan.cteArgs...), plan.args...), nil
}

func selectionCollections(ctx context.Context, db RowQuerier, ids []string) (map[string]selectionCollection, error) {
	out := make(map[string]selectionCollection, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	rows, _ := db.Query(ctx, `SELECT id, collection_type, COALESCE(query_definition::text, '{}') FROM library_collections WHERE id = ANY($1::text[])`, ids)
	found, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (selectionCollection, error) {
		var (
			c          selectionCollection
			definition string
		)
		err := row.Scan(&c.ID, &c.Type, &definition)
		c.Definition = []byte(definition)
		return c, err
	})
	if err != nil {
		return nil, fmt.Errorf("read selection collections: %w", err)
	}
	for _, c := range found {
		out[c.ID] = c
	}
	return out, nil
}

// CollectionItemOrder returns the members of a manual or synced library
// collection in the collection's own order, at most limit of them.
func CollectionItemOrder(ctx context.Context, db RowQuerier, collectionID string, limit int) ([]string, error) {
	rows, _ := db.Query(ctx, `SELECT media_item_id FROM library_collection_items WHERE collection_id = $1
		ORDER BY position, media_item_id LIMIT $2`, collectionID, limit)
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("read collection order: %w", err)
	}
	return ids, nil
}
