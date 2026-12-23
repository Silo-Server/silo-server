package catalog

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

// assertColumns compares a row's columns, read as text with NULL as "NULL".
func assertColumns(t *testing.T, pool *pgxpool.Pool, table, contentID string, want map[string]string) {
	t.Helper()
	cols := make([]string, 0, len(want))
	for col := range want {
		cols = append(cols, col)
	}
	slices.Sort(cols)
	exprs := make([]string, len(cols))
	for i, col := range cols {
		exprs[i] = fmt.Sprintf("COALESCE(%s::text, 'NULL')", col)
	}
	got := make([]string, len(cols))
	dests := make([]any, len(cols))
	for i := range got {
		dests[i] = &got[i]
	}
	query := fmt.Sprintf("SELECT %s FROM %s WHERE content_id = $1", strings.Join(exprs, ", "), table)
	if err := pool.QueryRow(context.Background(), query, contentID).Scan(dests...); err != nil {
		t.Fatalf("read %s %s: %v", table, contentID, err)
	}
	for i, col := range cols {
		if got[i] != want[col] {
			t.Errorf("%s.%s = %s, want %s", table, col, got[i], want[col])
		}
	}
}

// assertRatingSources compares the item's per-source rating rows.
func assertRatingSources(t *testing.T, pool *pgxpool.Pool, contentID string, want ...string) {
	t.Helper()
	var got []string
	if err := pool.QueryRow(context.Background(), `
		SELECT COALESCE(array_agg(source ORDER BY source), '{}') FROM media_item_rating_sources WHERE content_id = $1`,
		contentID).Scan(&got); err != nil {
		t.Fatalf("read rating sources: %v", err)
	}
	if !slices.Equal(got, want) {
		t.Errorf("rating sources = %v, want %v", got, want)
	}
}
