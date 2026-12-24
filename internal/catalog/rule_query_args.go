package catalog

import (
	"context"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/database"
)

// CheckRuleFunctions verifies that PostgreSQL can run both rule predicates
// before a frontend starts serving. The functions arrive in separate migrations.
func CheckRuleFunctions(ctx context.Context, pool *pgxpool.Pool) error {
	_, err := pool.Exec(ctx, "SELECT "+sidecarSubtitleLanguagesFunc+"(NULL::jsonb), "+dolbyVisionTracksFunc+"(NULL::jsonb)")
	return err
}

// ruleQueryArgs returns args for running sql: planned per run when sql carries
// a rule predicate whose cost depends on its value.
//
// The subtitle-language predicate reads indexes whose selectivity depends on
// the bound language. Under a cached named statement, PostgreSQL chooses
// between a plan made for the bound value and a generic plan by cost, and a
// generic plan has no value to estimate from: it can price a common language
// as rare and pick a much slower plan. The Dolby Vision predicate renders a
// literal IS TRUE or IS FALSE, so it does not depend on a bound value, but it
// can sit beside a parameterized rule, so a statement that carries it is
// planned per run too. It tests the final statement text, so a predicate nested in a source
// predicate, a display filter, or a base relation is seen too. A
// playback-quality ceiling is such a predicate as well (CeilingQueryArgs).
// Statements without any keep their cached statements and pay nothing.
func ruleQueryArgs(pool *pgxpool.Pool, sql string, args []any) []any {
	if !strings.Contains(sql, sidecarSubtitleLanguagesFunc) && !strings.Contains(sql, dolbyVisionTracksFunc) {
		return CeilingQueryArgs(pool, sql, args)
	}
	return database.PlanPerRunArgs(pool, args)
}

// CeilingQueryArgs returns args for running sql: planned per run when sql checks
// a viewer's playback-quality ceiling (MembershipCeilingSQL). How much of a
// library plays depends on the library and on the viewer's own libraries. A
// generic plan knows neither, and made a large library's pages twice as slow.
func CeilingQueryArgs(pool *pgxpool.Pool, sql string, args []any) []any {
	if !strings.Contains(sql, "movie_1080p_libraries") && !strings.Contains(sql, "movie_2160p_libraries") {
		return args
	}
	return database.PlanPerRunArgs(pool, args)
}

// query runs sql through q, planning it per run when it carries a rule
// predicate (ruleQueryArgs). The statements the query builder builds run
// through query or queryRow, except a pgx.Batch (see queryCursorPageRows) and
// the callers that call ruleQueryArgs themselves: personal_collection_counts.go,
// library_collection_page.go and history_source.go.
func (e *QueryExecutor) query(ctx context.Context, q rowQuerier, sql string, args []any) (pgx.Rows, error) {
	return q.Query(ctx, sql, ruleQueryArgs(e.Pool, sql, args)...) //nolint:rowserrcheck // the caller owns the rows and checks Err after reading them
}

// queryRow is query for a statement that returns one row.
func (e *QueryExecutor) queryRow(ctx context.Context, q searchIndexProviderQuerier, sql string, args []any) pgx.Row {
	return q.QueryRow(ctx, sql, ruleQueryArgs(e.Pool, sql, args)...)
}
