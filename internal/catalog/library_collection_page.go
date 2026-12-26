package catalog

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/models"
)

// CollectionPageOptions describes the viewer, ordering and folder filter for a
// collection page. OwnOrder uses the smart query's libraries for date added.
// A viewer or creator can choose the same sort but still use catalog dates.
type CollectionPageOptions struct {
	Access     AccessFilter
	Sort       QuerySort
	OwnOrder   bool
	MoviesOnly bool
}

// LibraryCollectionPage lists one window of the library collection c in the
// order opts.Sort gives, with the number of members opts.Access admits. limit <= 0 lists
// every member from offset on. It returns the member ids; the caller hydrates
// them.
//
// The membership and the sort run in SQL, as the native collection page runs
// them: a stored collection joins its membership table, and a smart collection
// keeps its own query's order and limit inside a membership subquery before qs
// orders the result. So the window is the page the native API lists for the
// same viewer and sort, and per-request work stays proportional to the page.
//
// The total and the window read one repeatable-read snapshot, so a sync that
// replaces the membership between them cannot shift the window against the
// total. A sort on viewer state the selected user store does not hold answers
// ErrCatalogStorageUnsupported, unwrapped, before any query.
//
// MoviesOnly applies after the smart query's membership limit, so later movies
// cannot replace excluded series.
func (r *CatalogResolver) LibraryCollectionPage(ctx context.Context, c *models.LibraryCollection, opts CollectionPageOptions, offset, limit int) ([]string, int, error) {
	access, qs := opts.Access, opts.Sort
	if r == nil || r.itemRepo == nil || r.itemRepo.pool == nil {
		return nil, 0, errors.New("library collection page requires a database pool")
	}
	def := QueryDefinition{Sort: qs}
	if err := r.requireQueryStore(ctx, def, access); err != nil {
		return nil, 0, err
	}

	executor, membership, err := r.libraryCollectionSource(ctx, c, access)
	if err != nil || executor == nil {
		return nil, 0, err
	}
	if scope := membership.Query.MediaScope; opts.MoviesOnly && scope != "" && scope != MediaScopeVideo && scope != "movie" {
		return []string{}, 0, nil
	}
	// The collection's own order and the fallback for hidden ratings read
	// date added from the libraries named by the query.
	ownDates := membership.Live && (opts.OwnOrder || r.isHiddenOwnFallback(ctx, c, qs))
	if ownDates {
		def.LibraryIDs = membership.Query.LibraryIDs
	}
	reader := executor
	switch {
	case opts.MoviesOnly && ownDates && !membership.Query.capped():
		// Every match is a member, so list the query itself. Testing
		// membership in a subquery sorts the whole collection for one page.
		def = membership.Query
		// The scope picks the movies. A source condition would keep the
		// executor from listing rare matches first (listingMatches).
		def.Sort, def.Limit, def.MediaScope = qs, nil, "movie"
		executor = r.queryExecutorForScope(def.MediaScope, nil)
		rows := limit + 1
		if limit <= 0 {
			rows = maxListingRows
		}
		if reader, err = executor.listingMatches(ctx, def, access, rows, max(offset, 0)); err != nil {
			return nil, 0, err
		}
	case opts.MoviesOnly:
		executor.SourceWhere += " AND mi.type = 'movie'"
	}

	tx, err := r.itemRepo.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, 0, fmt.Errorf("beginning library collection page: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	countSQL, countArgs, err := executor.buildCountQuery(def, access)
	if err != nil {
		return nil, 0, err
	}
	var total int
	if err := tx.QueryRow(ctx, countSQL, ruleQueryArgs(r.itemRepo.pool, countSQL, countArgs)...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("counting library collection members: %w", err)
	}
	offset = max(offset, 0)
	if total == 0 || offset >= total {
		return []string{}, total, nil
	}
	if limit <= 0 {
		// Every member, never the executor's default page of 20.
		limit = total
	}

	plan, err := reader.buildPreviewPagePlan(def, access, limit, offset)
	if err != nil {
		return nil, 0, err
	}
	sql, args := plan.idPageSQL()
	rows, err := tx.Query(ctx, sql, ruleQueryArgs(r.itemRepo.pool, sql, args)...)
	if err != nil {
		return nil, 0, fmt.Errorf("listing library collection members: %w", err)
	}
	ids := make([]string, 0, min(limit, total-offset))
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, 0, fmt.Errorf("scanning library collection member: %w", err)
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("listing library collection members: %w", err)
	}
	return ids, total, nil
}

// libraryCollectionSource keeps the same membership predicate for listing
// and named lookups. A nil executor means no members are visible.
func (r *CatalogResolver) libraryCollectionSource(ctx context.Context, c *models.LibraryCollection, access AccessFilter) (*QueryExecutor, LibraryCollectionMembership, error) {
	membership, err := r.catalogLibraryCollectionMembership(ctx, c, access)
	if err != nil {
		if errors.Is(err, ErrInvalidCatalogRequest) {
			// A stored query that no longer parses lists nothing, as every
			// other reader of a collection's members does; its page reports it.
			slog.DebugContext(ctx, "library collection query is unusable", "component", "catalog",
				"collection_id", c.ID, "error", err)
			return nil, membership, nil
		}
		return nil, membership, err
	}
	if membership.OutOfScope {
		return nil, membership, nil
	}

	// A smart collection reads its query's media scope; a stored one reads the
	// media items relation with no type test.
	executor := r.queryExecutorForScope(membership.Query.MediaScope, nil)
	if membership.Live {
		predicate, args, err := listedDefinitionPredicate(ctx,
			r.queryExecutorForScope(membership.Query.MediaScope, nil), membership.Query, stripCatalogUserScope(access))
		if err != nil {
			return nil, membership, err
		}
		executor.SourceWhere, executor.SourceArgs = predicate, args
	} else {
		executor.SourceWhere = "EXISTS (SELECT 1 FROM library_collection_items cursor_membership WHERE cursor_membership.collection_id=$1 AND cursor_membership.media_item_id=mi.content_id)"
		executor.SourceArgs = []any{c.ID}
	}
	return executor, membership, nil
}

// MatchingLibraryCollectionIDs intersects named candidates with the complete
// membership, including a smart query's order and limit. Recursive lookups
// also need the parent series to check the visibility of named episodes.
func (r *CatalogResolver) MatchingLibraryCollectionIDs(ctx context.Context, c *models.LibraryCollection, access AccessFilter, ids []string, includeSeries bool) ([]string, error) {
	source, membership, err := r.libraryCollectionSource(ctx, c, access)
	if err != nil || source == nil {
		return nil, err
	}
	candidates := func(arg int) string {
		sql := fmt.Sprintf("SELECT unnest($%d::text[]) AS content_id", arg)
		if includeSeries {
			sql += fmt.Sprintf(" UNION SELECT series_id FROM episodes WHERE content_id = ANY($%d)", arg)
		}
		return sql
	}
	if membership.Live && !membership.Query.capped() {
		// No limit picks the members, so match only the named titles rather
		// than sort every member to look for them.
		named := r.queryExecutorForScope(membership.Query.MediaScope, nil)
		named.SourceWhere, named.SourceArgs = "mi.content_id IN ("+candidates(1)+")", []any{ids}
		source.SourceWhere, source.SourceArgs, err = collectionDefinitionPredicate(named, membership.Query, stripCatalogUserScope(access))
		if err != nil {
			return nil, err
		}
	}
	args := append(source.SourceArgs, ids)
	sql := "SELECT mi.content_id FROM (" + candidates(len(args)) + ") mi WHERE " + source.SourceWhere
	rows, err := r.itemRepo.pool.Query(ctx, sql, ruleQueryArgs(r.itemRepo.pool, sql, args)...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// idPageSQL renders the plan's window as a list of content ids, exactly limit
// rows from the plan's offset, with the arguments it binds.
func (p previewPagePlan) idPageSQL() (string, []any) {
	args := append([]any{}, p.cteArgs...)
	args = append(args, p.args...)
	args = append(args, p.sortArgs...)
	args = append(args, p.limit)
	offsetClause := ""
	if p.offset > 0 {
		offsetClause = fmt.Sprintf(" OFFSET $%d", p.limitArgIdx+1)
		args = append(args, p.offset)
	}
	return fmt.Sprintf("%sSELECT mi.content_id %s %s %s LIMIT $%d%s",
		p.withClause(), p.fromClausePaged, p.whereClause, p.orderBy, p.limitArgIdx, offsetClause), args
}
