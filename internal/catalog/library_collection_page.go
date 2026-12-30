package catalog

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/models"
)

// LibraryCollectionPage lists one window of the library collection c in the
// order qs gives, with the number of members access admits. limit <= 0 lists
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
// total. The check for episode and season members, which picks how they are
// read, uses the same snapshot. A sort on viewer state the selected user store
// does not hold answers ErrCatalogStorageUnsupported, unwrapped, before any
// query.
func (r *CatalogResolver) LibraryCollectionPage(ctx context.Context, c *models.LibraryCollection, access AccessFilter, qs QuerySort, offset, limit int) ([]string, int, error) {
	if r == nil || r.itemRepo == nil || r.itemRepo.pool == nil {
		return nil, 0, errors.New("library collection page requires a database pool")
	}
	def := QueryDefinition{Sort: qs}
	if err := r.requireQueryStore(ctx, def, access); err != nil {
		return nil, 0, err
	}

	membership, err := r.catalogLibraryCollectionMembership(ctx, c, access)
	if err != nil {
		if errors.Is(err, ErrInvalidCatalogRequest) {
			// A stored query that no longer parses lists nothing, as every
			// other reader of a collection's members does; its page reports it.
			slog.DebugContext(ctx, "library collection query is unusable", "component", "catalog",
				"collection_id", c.ID, "error", err)
			return []string{}, 0, nil
		}
		return nil, 0, err
	}
	if membership.OutOfScope {
		return []string{}, 0, nil
	}

	// A smart collection reads its query's media scope; a stored one reads the
	// media items relation with no type test.
	executor := r.queryExecutorForScope(membership.Query.MediaScope, nil)
	if membership.Live {
		if r.isHiddenOwnFallback(ctx, c, qs) {
			// The fallback keeps the libraries the query names, so date added
			// reads the date each title entered them, as the query's own
			// listing does. A sort someone chose reads the catalog dates.
			def.LibraryIDs = membership.Query.LibraryIDs
		}
		predicate, args, err := listedDefinitionPredicate(ctx,
			r.queryExecutorForScope(membership.Query.MediaScope, nil), membership.Query, stripCatalogUserScope(access))
		if err != nil {
			return nil, 0, err
		}
		executor.SourceWhere, executor.SourceArgs = predicate, args
	}

	tx, err := r.itemRepo.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, 0, fmt.Errorf("beginning library collection page: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if !membership.Live {
		executor.SourceWhere = libraryMembershipSourceWhere
		executor.SourceArgs = []any{c.ID}
		def, access, err = readLibraryCollectionMembers(ctx, tx, executor, c.ID, def, access)
		if err != nil {
			return nil, 0, err
		}
	}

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

	plan, err := executor.buildPreviewPagePlan(def, access, limit, offset)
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
