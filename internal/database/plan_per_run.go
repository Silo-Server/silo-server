package database

import (
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// PlanPerRunArgs runs a query without a server-side named prepared statement,
// so PostgreSQL plans each execution for its bound values instead of switching
// the statement to a generic plan after five executions on one connection. Use
// it for a query whose cost depends on its arguments, such as a scope that is
// one folder on one call and a whole library on the next: a generic plan has
// no values to estimate from and can be orders of magnitude slower.
//
// Pass the query's arguments through it: pool.Query(ctx, sql,
// PlanPerRunArgs(pool, args)...). When the pool uses cached statements it
// selects QueryExecModeCacheDescribe (or QueryExecModeDescribeExec if the
// description cache is disabled); a pool already configured with an unnamed
// or simple execution mode keeps its configured mode.
func PlanPerRunArgs(pool *pgxpool.Pool, args []any) []any {
	var connConfig *pgx.ConnConfig
	if pool != nil {
		if cfg := pool.Config(); cfg != nil {
			connConfig = cfg.ConnConfig
		}
	}
	mode, ok := planPerRunMode(connConfig)
	if !ok {
		return args
	}
	return append([]any{mode}, args...)
}

// planPerRunMode returns the execution mode that plans each run for a
// connection configuration, and false when the configured mode already does.
func planPerRunMode(connConfig *pgx.ConnConfig) (pgx.QueryExecMode, bool) {
	if connConfig == nil {
		return pgx.QueryExecModeCacheDescribe, true
	}
	switch connConfig.DefaultQueryExecMode {
	case 0, pgx.QueryExecModeCacheStatement:
		if connConfig.DescriptionCacheCapacity <= 0 {
			return pgx.QueryExecModeDescribeExec, true
		}
		return pgx.QueryExecModeCacheDescribe, true
	default:
		return 0, false
	}
}
