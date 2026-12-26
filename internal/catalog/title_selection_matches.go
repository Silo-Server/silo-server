package catalog

import (
	"context"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
)

// MatchingTitleCollections reports which resolved sources yield at least
// one title. Use the same selection as a build, including the Smart rule's
// own sort and limit. Batch the existence checks without enumerating members.
func (e *QueryExecutor) MatchingTitleCollections(ctx context.Context, db RowQuerier, sources map[string]TitleCollection, filter AccessFilter) (map[string]bool, error) {
	found := make(map[string]bool, len(sources))
	var queries []collectionCountStatement
	for id, source := range sources {
		sel := TitleSelection{Types: MediaScopeItemTypes(MediaScopeVideo), Access: filter, Collections: []TitleCollection{source}}
		with, from, where, args, err := e.titleSelectionSQL(ctx, db, sel)
		if err != nil {
			return nil, err
		}
		if where != "" {
			queries = append(queries, collectionCountStatement{id: id, sql: with + "SELECT 1 " + from + " " + where, args: args})
		}
	}
	if len(queries) == 0 {
		return found, nil
	}
	for _, batch := range collectionCountBatches(queries) {
		parts := make([]string, 0, len(batch))
		var args []any
		for _, q := range batch {
			args = append(args, q.id)
			parts = append(parts, fmt.Sprintf("SELECT $%d::text WHERE EXISTS (%s)", len(args), rebindSQLPlaceholders(q.sql, len(args))))
			args = append(args, q.args...)
		}
		rows, err := e.query(ctx, db, strings.Join(parts, " UNION ALL "), args)
		if err != nil {
			return nil, err
		}
		ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return nil, err
		}
		for _, id := range ids {
			found[id] = true
		}
	}
	return found, nil
}
