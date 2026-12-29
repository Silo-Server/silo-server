package catalog

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// TestListTotalReadsOnlyTheIndexDB pins that a list's exact total is an
// index-only count, for an unrestricted viewer and a library-restricted one.
// media_items rows are wide, so a count that reads them costs many times as
// much and grows with the whole library.
func TestListTotalReadsOnlyTheIndexDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	const prefix = "list-total-"
	t.Cleanup(func() {
		if _, err := pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id LIKE $1`, prefix+"%"); err != nil {
			t.Error(err)
		}
	})
	// Two chapters and two later arrivals overlap on item 3. The library
	// total must exclude it just once, and include rows at the cutoff.
	snapshot := time.Now().UTC().Truncate(time.Microsecond)
	if _, err := pool.Exec(ctx, `INSERT INTO media_items (content_id, type, title, overview, created_at)
		SELECT $1 || n, CASE WHEN n = 1 THEN 'manga' WHEN n IN (2,3) THEN 'ebook' ELSE 'movie' END,
			'Title ' || n, repeat(md5(n::text), 30),
			$2::timestamptz + CASE WHEN n IN (3,4) THEN interval '1 second' ELSE interval '0' END
		FROM generate_series(1, 2000) n`, prefix, snapshot); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO manga_chapters (chapter_content_id, series_content_id)
		VALUES ($1, $3), ($2, $3)`, prefix+"2", prefix+"3", prefix+"1"); err != nil {
		t.Fatal(err)
	}
	var folder int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name) VALUES ('movies', 'list-total') RETURNING id`).Scan(&folder); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = $1`, folder); err != nil {
			t.Error(err)
		}
	})
	if _, err := pool.Exec(ctx, `INSERT INTO media_item_libraries (content_id, media_folder_id)
		SELECT content_id, $2 FROM media_items WHERE content_id LIKE $1`, prefix+"%", folder); err != nil {
		t.Fatal(err)
	}
	// An index-only scan needs the visibility map VACUUM writes.
	if _, err := pool.Exec(ctx, `VACUUM (ANALYZE) media_items, media_item_libraries`); err != nil {
		t.Fatal(err)
	}
	// A table this small can be cheaper to scan whole, which a library is not.
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SET LOCAL enable_seqscan = off; SET LOCAL enable_bitmapscan = off"); err != nil {
		t.Fatal(err)
	}
	executor := &QueryExecutor{Pool: pool, SnapshotAt: &snapshot}
	def := QueryDefinition{MediaScope: "movie", Sort: QuerySort{Field: "title", Order: "asc"}}
	for name, access := range map[string]AccessFilter{"unrestricted": {}, "restricted": {AllowedLibraryIDs: []int{folder}}} {
		query, args, err := executor.buildCountQuery(def, access)
		if err != nil {
			t.Fatal(err)
		}
		var raw []byte
		if err := tx.QueryRow(ctx, "EXPLAIN (FORMAT JSON) "+query, args...).Scan(&raw); err != nil {
			t.Fatalf("%s: %v\n%s", name, err, query)
		}
		var plan []struct{ Plan listTotalPlanNode }
		if err := json.Unmarshal(raw, &plan); err != nil {
			t.Fatal(err)
		}
		if scan := plan[0].Plan.scanOf("media_items"); scan != "Index Only Scan" {
			t.Errorf("%s: total reads media_items by %q, want an index-only scan\n%s", name, scan, strings.TrimSpace(string(raw)))
		}
	}

	// A single library's unfiltered total can count its memberships and
	// check only items newer than the snapshot, even in a mixed library.
	library := QueryDefinition{LibraryIDs: []int{folder}, Sort: def.Sort}
	query, args, err := executor.buildCountQuery(library, AccessFilter{})
	if err != nil {
		t.Fatal(err)
	}
	var total int
	if err := tx.QueryRow(ctx, query, args...).Scan(&total); err != nil {
		t.Fatal(err)
	}
	if total != 1997 {
		t.Errorf("library total = %d, want 1997", total)
	}
	var plan []struct{ Plan listTotalPlanNode }
	if err := tx.QueryRow(ctx, "EXPLAIN (ANALYZE, TIMING OFF, FORMAT JSON) "+query, args...).Scan(&plan); err != nil {
		t.Fatal(err)
	}
	if reads := plan[0].Plan.itemRows(); reads > 100 {
		t.Errorf("library total read %.0f media_items rows, want at most 100", reads)
	}
}

type listTotalPlanNode struct {
	NodeType string              `json:"Node Type"`
	Relation string              `json:"Relation Name"`
	Rows     float64             `json:"Actual Rows"`
	Loops    float64             `json:"Actual Loops"`
	Filtered float64             `json:"Rows Removed by Filter"`
	Plans    []listTotalPlanNode `json:"Plans"`
}

func (n listTotalPlanNode) itemRows() float64 {
	var rows float64
	if n.Relation == "media_items" {
		rows = (n.Rows + n.Filtered) * n.Loops
	}
	for _, child := range n.Plans {
		rows += child.itemRows()
	}
	return rows
}

func (n listTotalPlanNode) scanOf(relation string) string {
	if n.Relation == relation {
		return n.NodeType
	}
	for _, child := range n.Plans {
		if scan := child.scanOf(relation); scan != "" {
			return scan
		}
	}
	return ""
}
