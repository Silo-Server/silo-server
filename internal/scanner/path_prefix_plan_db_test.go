package scanner

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// TestFolderPathPrefixQueryUsesPathRangeUnderGenericPlanDB pins the plan of
// subtree file reads. pgx prepares its statements, and PostgreSQL can switch a
// prepared statement to a generic plan after five executions. A generic plan
// cannot turn a parameterized LIKE into index bounds, so it would read every
// file of the folder and filter them; the range bounds keep the subtree read
// on the (media_folder_id, file_path text_pattern_ops) index.
func TestFolderPathPrefixQueryUsesPathRangeUnderGenericPlanDB(t *testing.T) {
	ctx := t.Context()
	pool := newScannerTestPool(t)
	folderID := seedDeadRootTestFolder(t, pool, "series", "Path prefix generic plan")
	base := fmt.Sprintf("/prefix-plan-%d", time.Now().UnixNano())
	if _, err := pool.Exec(ctx, `
		INSERT INTO media_files (media_folder_id, file_path, file_size)
		SELECT $1, $2 || '/show-' || (g / 50) || '/episode-' || g || '.mkv', 1024
		FROM generate_series(1, 10000) g
	`, folderID, base); err != nil {
		t.Fatalf("seed folder files: %v", err)
	}
	if _, err := pool.Exec(ctx, `ANALYZE media_files`); err != nil {
		t.Fatalf("analyze media_files: %v", err)
	}

	query, _ := folderPathPrefixQuery(fileColumns, folderID, base+"/show-7")
	requirePathRangeIndexed(t, pool, query, "media_files", "file_path", "$3", "$4")
}

// TestListRootsWithCatalogedFilesUsesPathRangeUnderGenericPlanDB pins the plan
// of the empty-root check. A root with no rows has nothing to stop the EXISTS
// early, so a plan without index bounds on file_path reads every file of the
// folder on each scan for as long as a mount stays dropped. It takes a few
// seconds: the planner needs analyzed statistics on a folder large enough
// that a sequential read costs more than the index.
func TestListRootsWithCatalogedFilesUsesPathRangeUnderGenericPlanDB(t *testing.T) {
	ctx := t.Context()
	pool := newScannerTestPool(t)
	folderID := seedDeadRootTestFolder(t, pool, "series", "Cataloged roots generic plan")
	if _, err := pool.Exec(ctx, `
		INSERT INTO media_files (media_folder_id, file_path, file_size)
		SELECT $1, $2 || '/show-' || (g / 50) || '/episode-' || g || '.mkv', 1024
		FROM generate_series(1, 10000) g
	`, folderID, fmt.Sprintf("/cataloged-plan-%d", time.Now().UnixNano())); err != nil {
		t.Fatalf("seed folder files: %v", err)
	}
	if _, err := pool.Exec(ctx, `ANALYZE media_files`); err != nil {
		t.Fatalf("analyze media_files: %v", err)
	}

	requirePathRangeIndexed(t, pool, listRootsWithCatalogedFilesSQL, "media_files", "file_path", "", "")
}

// requirePathRangeIndexed fails the test unless the generic plan PostgreSQL
// would use for query, once a prepared statement switches to one, reads
// relation only through indexes that bound column; see requirePlanBoundsPath.
func requirePathRangeIndexed(t *testing.T, pool *pgxpool.Pool, query, relation, column, lower, upper string) {
	t.Helper()
	ctx := t.Context()
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	// GENERIC_PLAN plans the statement with its $n placeholders unbound, which
	// only the simple query protocol accepts.
	requirePlanBoundsPath(t, explainPlanJSON(t, conn, `EXPLAIN (GENERIC_PLAN, FORMAT JSON) `+query), relation, column, lower, upper)
}

// explainPlanJSON runs an EXPLAIN (FORMAT JSON) statement over the simple query
// protocol and returns its one JSON document.
func explainPlanJSON(t *testing.T, conn *pgxpool.Conn, explain string) []byte {
	t.Helper()
	results, err := conn.Conn().PgConn().Exec(t.Context(), explain).ReadAll()
	if err != nil || len(results) != 1 || len(results[0].Rows) != 1 {
		t.Fatalf("explain %.60q: %v", explain, err)
	}
	return results[0].Rows[0][0]
}

// requirePlanBoundsPath fails the test unless every scan of relation in the plan
// raw is an index scan whose condition bounds column: an equality on it, or both
// range bounds. At least one scan must carry both bounds. With C collation,
// PostgreSQL can use a regular text index (>= and <) instead of a
// text_pattern_ops index (~>=~ and ~<~). The check walks the whole plan, so every
// branch under a BitmapOr counts: one branch bounded by the folder alone would
// read every row of the folder and filter them. A non-empty lower or upper is
// the operand a range bound must have: a generic plan keeps the statement's
// $n placeholders, so a bound that is a constant there was not planned from
// the placeholder; a custom plan folds the arguments in, and passes "".
func requirePlanBoundsPath(t *testing.T, raw []byte, relation, column, lower, upper string) {
	t.Helper()
	var explained []struct {
		Plan planNode `json:"Plan"`
	}
	if err := json.Unmarshal(raw, &explained); err != nil || len(explained) != 1 {
		t.Fatalf("decode plan %s: %v", raw, err)
	}
	var bothBounds bool
	var scans []string
	explained[0].Plan.walkRelation("", func(node planNode, scanned string) {
		if scanned != relation {
			return
		}
		if node.NodeType == "Seq Scan" {
			t.Errorf("plan reads %s sequentially: %s", relation, raw)
		}
		if node.IndexName == "" {
			return
		}
		scans = append(scans, node.NodeType+" "+node.IndexName+" "+node.IndexCond)
		equal := strings.Contains(node.IndexCond, column+" = ")
		hasRange := func(lowerOp, upperOp string) bool {
			return strings.Contains(node.IndexCond, column+" "+lowerOp+" "+lower) &&
				strings.Contains(node.IndexCond, column+" "+upperOp+" "+upper)
		}
		both := hasRange("~>=~", "~<~") || hasRange(">=", "<")
		if !equal && !both {
			t.Errorf("plan scans %s by index %s without bounding %s: %s", relation, node.IndexName, column, node.IndexCond)
		}
		bothBounds = bothBounds || both
	})
	if len(scans) == 0 {
		t.Fatalf("plan has no index scan of %s: %s", relation, raw)
	}
	if !bothBounds {
		t.Fatalf("plan does not bound %s from both sides in an index condition: %q", column, scans)
	}
}

type planNode struct {
	NodeType     string     `json:"Node Type"`
	RelationName string     `json:"Relation Name"`
	IndexName    string     `json:"Index Name"`
	IndexCond    string     `json:"Index Cond"`
	Plans        []planNode `json:"Plans"`
}

// walkRelation visits every node with the relation it reads: its own, or the
// nearest ancestor's, since a Bitmap Index Scan has no relation of its own and
// serves the Bitmap Heap Scan above it.
func (n planNode) walkRelation(relation string, visit func(planNode, string)) {
	if n.RelationName != "" {
		relation = n.RelationName
	}
	visit(n, relation)
	for _, child := range n.Plans {
		child.walkRelation(relation, visit)
	}
}
