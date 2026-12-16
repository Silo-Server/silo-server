package database

import (
	"testing"

	"github.com/jackc/pgx/v5"
)

// The catalog's facet queries chose these modes before the helper moved here:
// a pool on cached statements switches to the description cache (or describe
// and exec when that cache is off); any other configured mode is kept.
func TestPlanPerRunMode(t *testing.T) {
	for _, tc := range []struct {
		name   string
		config *pgx.ConnConfig
		mode   pgx.QueryExecMode
		ok     bool
	}{
		{"no configuration", nil, pgx.QueryExecModeCacheDescribe, true},
		{"cached statements", &pgx.ConnConfig{DefaultQueryExecMode: pgx.QueryExecModeCacheStatement, DescriptionCacheCapacity: 512}, pgx.QueryExecModeCacheDescribe, true},
		{"cached statements without a description cache", &pgx.ConnConfig{DefaultQueryExecMode: pgx.QueryExecModeCacheStatement}, pgx.QueryExecModeDescribeExec, true},
		{"unset mode", &pgx.ConnConfig{DescriptionCacheCapacity: 512}, pgx.QueryExecModeCacheDescribe, true},
		{"description cache", &pgx.ConnConfig{DefaultQueryExecMode: pgx.QueryExecModeCacheDescribe}, 0, false},
		{"simple protocol", &pgx.ConnConfig{DefaultQueryExecMode: pgx.QueryExecModeSimpleProtocol}, 0, false},
		{"exec", &pgx.ConnConfig{DefaultQueryExecMode: pgx.QueryExecModeExec}, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mode, ok := planPerRunMode(tc.config)
			if ok != tc.ok || (ok && mode != tc.mode) {
				t.Errorf("planPerRunMode = %v, %v, want %v, %v", mode, ok, tc.mode, tc.ok)
			}
		})
	}
}

func TestPlanPerRunArgsKeepsTheArguments(t *testing.T) {
	args := []any{1, "a"}
	got := PlanPerRunArgs(nil, args)
	if len(got) != 3 || got[0] != pgx.QueryExecModeCacheDescribe || got[1] != 1 || got[2] != "a" {
		t.Errorf("PlanPerRunArgs(nil, %v) = %v, want the description-cache mode then the arguments", args, got)
	}
	if len(args) != 2 {
		t.Errorf("the caller's arguments changed to %v", args)
	}
}
