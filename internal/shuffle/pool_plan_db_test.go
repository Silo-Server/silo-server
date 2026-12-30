package shuffle

import (
	"encoding/json"
	"os"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

type shufflePlan struct {
	Relation string        `json:"Relation Name"`
	Rows     float64       `json:"Actual Rows"`
	Loops    float64       `json:"Actual Loops"`
	Filtered float64       `json:"Rows Removed by Filter"`
	Children []shufflePlan `json:"Plans"`
}

// rowsRead counts the rows the plan's scans of table read.
func (p shufflePlan) rowsRead(table string) float64 {
	var rows float64
	if p.Relation == table {
		rows = (p.Rows + p.Filtered) * p.Loops
	}
	for _, child := range p.Children {
		rows += child.rowsRead(table)
	}
	return rows
}

// TestMixedCollectionShuffleReadsOnlyItsMembersDB pins that a collection mixing
// series with a season and an episode reads its own episodes and files, not
// every one on the server, and lists an episode that is a member more than one
// way once.
func TestMixedCollectionShuffleReadsOnlyItsMembersDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(ctx) }()
	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := tx.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	// 200 series of 100 episodes, each with a file.
	exec(`SET LOCAL session_replication_role = replica`)
	var library int
	if err := tx.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('series', 'shuffle-plan', true) RETURNING id`).Scan(&library); err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO media_items (content_id, type, title, status)
		SELECT 'shuffle-plan-' || s, 'series', 'Show ' || s, 'matched' FROM generate_series(1, 200) s`)
	exec(`INSERT INTO episodes (content_id, series_id, season_id, season_number, episode_number, title)
		SELECT 'shuffle-plan-' || s || '-e' || e, 'shuffle-plan-' || s, 'shuffle-plan-' || s || '-s1', 1, e, 'Episode ' || e
		FROM generate_series(1, 200) s, generate_series(1, 100) e`)
	exec(`INSERT INTO media_files (media_folder_id, file_path, file_size, content_id, episode_id, season_number, episode_number)
		SELECT $1, '/' || content_id || '.mkv', 1, series_id, content_id, 1, episode_number
		FROM episodes WHERE series_id LIKE 'shuffle-plan-%'`, library)
	exec(`ANALYZE media_items, episodes, media_files, media_folders`)
	// A library this small is cheap to join whole, which a large one is not.
	exec(`SET LOCAL enable_hashjoin = off`)
	exec(`SET LOCAL enable_mergejoin = off`)

	// Series 1 to 5, a season of series 5 and another, an episode of series 1
	// and another: 500 + 100 + 1 episodes.
	p := pool{
		episodes:   true,
		seriesIDs:  []string{"shuffle-plan-1", "shuffle-plan-2", "shuffle-plan-3", "shuffle-plan-4", "shuffle-plan-5"},
		seasonIDs:  []string{"shuffle-plan-5-s1", "shuffle-plan-6-s1"},
		episodeIDs: []string{"shuffle-plan-1-e1", "shuffle-plan-7-e1"},
	}
	const items = 601
	var args []any
	sql := candidates(p, catalog.AccessFilter{}, false, &args)
	rows, err := tx.Query(ctx, sql, args...)
	if err != nil {
		t.Fatal(err)
	}
	got, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(got)
	if distinct := len(slices.Compact(slices.Clone(got))); len(got) != items || distinct != items {
		t.Errorf("candidates = %d rows, %d distinct, want %d", len(got), distinct, items)
	}

	// pick's statement is cached, so it runs under both kinds of plan.
	for _, mode := range []string{"force_custom_plan", "force_generic_plan"} {
		exec(`SET LOCAL plan_cache_mode = ` + mode)
		var raw []byte
		if err := tx.QueryRow(ctx, `EXPLAIN (ANALYZE, FORMAT JSON) `+sql, args...).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var documents []struct {
			Plan shufflePlan `json:"Plan"`
		}
		if err := json.Unmarshal(raw, &documents); err != nil || len(documents) != 1 {
			t.Fatalf("decoding the plan: %v, %d plans", err, len(documents))
		}
		for _, table := range []string{"episodes", "media_files"} {
			if read := documents[0].Plan.rowsRead(table); read > 3*items {
				t.Errorf("%s: read %.0f rows of %s for %d items:\n%s", mode, read, table, items, raw)
			}
		}
	}
}
