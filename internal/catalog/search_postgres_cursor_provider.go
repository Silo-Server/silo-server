package catalog

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
)

// postgresCursorConfig names the meaning of the relevance keys a cursor
// carries. Change it whenever a key's meaning changes, so a cursor issued
// before the change is rejected rather than seeking with keys it cannot match.
// v4: name_prefix narrows a search's ranked rows. Before, it took part in
// matching when the search had rule groups and was ignored otherwise, so a
// prefixed cursor's keys and consumed count refer to other rows.
const postgresCursorConfig = "postgres-relevance-v4"

// postgresOperatorsCursorConfig is postgresCursorConfig for a search with
// CatalogSearchRequest.operators. Its later pages apply them too, whatever is known of the
// server's libraries by then.
const postgresOperatorsCursorConfig = postgresCursorConfig + "-operators"

func (p *PostgresSearchProvider) searchCursorPage(ctx context.Context, req CatalogSearchRequest) (*CatalogSearchResult, error) {
	var after *SearchCursor
	if cursor := req.Continuation; cursor != nil {
		if cursor.Provider != SearchProviderPostgres || cursor.Config != postgresCursorConfig && cursor.Config != postgresOperatorsCursorConfig {
			return nil, ErrCatalogCursorChanged
		}
		after, req.operators = cursor.Postgres, cursor.Config == postgresOperatorsCursorConfig
	}
	config := postgresCursorConfig
	if req.operators {
		config = postgresOperatorsCursorConfig
	}
	options := SearchCursorOptions{Definition: req.Definition, Operators: req.operators}
	if req.Seek != nil {
		var err error
		after, err = p.itemRepo.SeekSearchCursor(ctx, req.Query, req.ItemTypes, *req.Seek, after, req.Access, options)
		if errors.Is(err, pgx.ErrNoRows) {
			return &CatalogSearchResult{Provider: SearchProviderPostgres, Mode: searchModeKeyword, CursorScope: req.Continuation}, nil
		}
		if err != nil {
			return nil, err
		}
	}
	page, err := p.itemRepo.SearchCursorPage(ctx, req.Query, req.ItemTypes, req.Limit, after, req.Access, !req.SkipTotal, options)
	if err != nil {
		return nil, err
	}
	wrap := func(cursor *SearchCursor) *CatalogSearchCursor {
		if cursor == nil {
			return nil
		}
		return &CatalogSearchCursor{Provider: SearchProviderPostgres, Config: config, Postgres: cursor}
	}
	return &CatalogSearchResult{Items: page.Items, Total: page.Total, TotalExact: page.TotalExact,
		HasMore: page.HasMore, Next: wrap(page.Next), CursorScope: wrap(page.Scope), Provider: SearchProviderPostgres, Mode: searchModeKeyword}, nil
}
