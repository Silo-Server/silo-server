package pgstore

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

// rollupCapture records the rollups whose SQL contains match, which go out in
// a batch with their plan setting.
type rollupCapture struct {
	match      string
	statements []rollupStatement
}

type rollupStatement struct {
	query string
	args  []any
}

func (*rollupCapture) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	return ctx
}

func (*rollupCapture) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (*rollupCapture) TraceBatchStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceBatchStartData) context.Context {
	return ctx
}

func (c *rollupCapture) TraceBatchQuery(_ context.Context, _ *pgx.Conn, data pgx.TraceBatchQueryData) {
	if strings.Contains(data.SQL, c.match) {
		c.statements = append(c.statements, rollupStatement{data.SQL, slices.Clone(data.Args)})
	}
}

func (*rollupCapture) TraceBatchEnd(context.Context, *pgx.Conn, pgx.TraceBatchEndData) {}

type rollupPlanNode struct {
	Relation   string           `json:"Relation Name"`
	Index      string           `json:"Index Name"`
	Rows       float64          `json:"Actual Rows"`
	Loops      float64          `json:"Actual Loops"`
	FilterRows float64          `json:"Rows Removed by Filter"`
	Children   []rollupPlanNode `json:"Plans"`
}

// explainGenericRollup runs EXPLAIN ANALYZE on the generic plan of a captured
// rollup statement.
func explainGenericRollup(t *testing.T, pool *pgxpool.Pool, statement rollupStatement) ([]byte, rollupPlanNode) {
	t.Helper()
	conn, err := pool.Acquire(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	if _, err := conn.Exec(t.Context(), "SET plan_cache_mode = force_generic_plan; PREPARE captured_rollup AS "+statement.query); err != nil {
		t.Fatal(err)
	}
	// EXECUTE takes its arguments as SQL text, so pgx interpolates them.
	var raw []byte
	err = conn.QueryRow(t.Context(), "EXPLAIN (ANALYZE, FORMAT JSON) EXECUTE captured_rollup($1, $2, $3)",
		append([]any{pgx.QueryExecModeSimpleProtocol}, statement.args...)...).Scan(&raw)
	if _, deallocErr := conn.Exec(context.WithoutCancel(t.Context()), "DEALLOCATE captured_rollup; RESET plan_cache_mode"); deallocErr != nil {
		t.Fatal(deallocErr)
	}
	if err != nil {
		t.Fatal(err)
	}
	var documents []struct {
		Plan rollupPlanNode `json:"Plan"`
	}
	if err := json.Unmarshal(raw, &documents); err != nil || len(documents) != 1 {
		t.Fatalf("plan documents = %d, err %v", len(documents), err)
	}
	return raw, documents[0].Plan
}

// progressReads lists the index and the rows read, including those a filter
// then discarded, of each scan of user_watch_progress in the plan.
func (n rollupPlanNode) progressReads() (indexes []string, rows float64) {
	if n.Relation == "user_watch_progress" {
		indexes = append(indexes, n.Index)
		rows = (n.Rows + n.FilterRows) * n.Loops
	}
	for _, child := range n.Children {
		childIndexes, childRows := child.progressReads()
		indexes = append(indexes, childIndexes...)
		rows += childRows
	}
	return indexes, rows
}

func (n rollupPlanNode) episodeScans() float64 {
	var scans float64
	if n.Relation == "episodes" || n.Relation == "episode_libraries" {
		scans = n.Loops
	}
	for _, child := range n.Children {
		scans += child.episodeScans()
	}
	return scans
}

// seriesKeyRangeFixtureSQL builds the series page of
// TestSeriesWatchCountsReadsProgressByKeyRangeDB in temporary tables that
// mirror the migrated columns' collation and indexes.
const seriesKeyRangeFixtureSQL = `
		CREATE TEMP TABLE episodes (content_id text COLLATE "C" PRIMARY KEY, series_id text COLLATE "C",
			season_number integer, episode_number integer);
		CREATE INDEX ON episodes (series_id, season_number, episode_number);
		CREATE INDEX ON episodes (content_id) INCLUDE (series_id);
		CREATE INDEX ON episodes (series_id, content_id)
			WHERE NOT starts_with(series_id, 'series-')
			   OR NOT starts_with(content_id, 'episode-' || substr(series_id, 8) || '-');
		CREATE TEMP TABLE episode_libraries (episode_id text COLLATE "C", media_folder_id integer,
			PRIMARY KEY (episode_id, media_folder_id));
		CREATE TEMP TABLE user_watch_progress (user_id integer, profile_id text, media_item_id text COLLATE "C",
			position_seconds double precision, completed boolean, updated_at timestamptz,
			PRIMARY KEY (user_id, profile_id, media_item_id));
		CREATE INDEX idx_uwp_profile_completed_cursor ON user_watch_progress
			(user_id, profile_id, updated_at DESC, media_item_id DESC) WHERE completed;
		CREATE TEMP TABLE user_history_hidden_items (user_id integer, profile_id text, media_item_id text COLLATE "C",
			hidden_before timestamptz, PRIMARY KEY (user_id, profile_id, media_item_id));
		CREATE TEMP TABLE user_watch_history (user_id integer, profile_id text, media_item_id text COLLATE "C",
			completed boolean, watched_at timestamptz);
		CREATE INDEX ON user_watch_history (user_id, profile_id, media_item_id, watched_at DESC) WHERE completed;

		-- series-tvdb-1: twenty anchored episodes, the last unavailable, the
		-- nineteenth in two libraries, plus one available episode with a
		-- generated ID. series-tvdb-10 owns an episode whose ID carries
		-- series-tvdb-1's anchor. local-abc has no anchored IDs. series-tvdb-2
		-- has no available episode.
		INSERT INTO episodes SELECT 'episode-tvdb-1-1-' || n, 'series-tvdb-1', 1, n FROM generate_series(1, 20) n;
		INSERT INTO episodes VALUES ('generated-1', 'series-tvdb-1', 2, 1);
		INSERT INTO episodes SELECT 'episode-tvdb-10-1-' || n, 'series-tvdb-10', 1, n FROM generate_series(1, 5) n;
		INSERT INTO episodes VALUES ('episode-tvdb-1-9-9', 'series-tvdb-10', 9, 9);
		INSERT INTO episodes SELECT 'local-abc-' || n, 'local-abc', 1, n FROM generate_series(1, 4) n;
		INSERT INTO episodes VALUES ('episode-tvdb-2-1-1', 'series-tvdb-2', 1, 1);
		-- Give the planner a catalog large enough to prefer range scans.
		INSERT INTO episodes SELECT 'episode-tvdb-' || s || '-1-' || n, 'series-tvdb-' || s, 1, n
			FROM generate_series(100, 299) s, generate_series(1, 50) n;
		INSERT INTO episode_libraries SELECT content_id, 1 FROM episodes
			WHERE content_id NOT IN ('episode-tvdb-1-1-20', 'episode-tvdb-2-1-1');
		INSERT INTO episode_libraries VALUES ('episode-tvdb-1-1-19', 2);

		-- The profile finished ten thousand other titles, which the
		-- completed-progress index would otherwise offer for each range.
		INSERT INTO user_watch_progress SELECT 1, 'p', 'movie-' || n, 0, TRUE, now() - interval '1 day'
			FROM generate_series(1, 5000) n;
		INSERT INTO user_watch_progress SELECT 1, 'p', 'episode-tvdb-9-1-' || n, 0, TRUE, now() - interval '1 day'
			FROM generate_series(1, 5000) n;
		INSERT INTO user_watch_progress VALUES
			(1, 'p', 'episode-tvdb-1-1-1', 0, TRUE, '2026-01-01'),
			(1, 'p', 'episode-tvdb-1-1-2', 100, FALSE, '2026-01-01'),
			-- Completed, then hidden: not watched.
			(1, 'p', 'episode-tvdb-1-1-4', 0, TRUE, '2026-01-01'),
			-- Resumed after its finished play was hidden: in progress.
			(1, 'p', 'episode-tvdb-1-1-5', 60, FALSE, '2026-03-01'),
			(1, 'p', 'episode-tvdb-1-1-20', 0, TRUE, '2026-01-01'),
			(1, 'p', 'episode-tvdb-1-9-9', 0, TRUE, '2026-01-01'),
			(1, 'p', 'episode-tvdb-10-1-1', 0, TRUE, '2026-01-01'),
			(1, 'p', 'local-abc-1', 0, TRUE, '2026-01-01'),
			(1, 'p', 'local-abc-2', 30, FALSE, '2026-01-01'),
			(1, 'other', 'episode-tvdb-1-1-7', 0, TRUE, '2026-01-01');
		INSERT INTO user_watch_history VALUES
			(1, 'p', 'episode-tvdb-1-1-3', TRUE, '2026-01-01'),
			(1, 'p', 'episode-tvdb-1-1-5', TRUE, '2026-01-01'),
			(1, 'p', 'episode-tvdb-1-1-6', FALSE, '2026-01-01'),
			(1, 'p', 'generated-1', TRUE, '2026-01-01'),
			(1, 'p', 'local-abc-3', TRUE, '2026-01-01'),
			(1, 'other', 'episode-tvdb-1-1-8', TRUE, '2026-01-01'),
			-- Rewatches: every play at or before the hide cutoff is hidden
			-- (9, 11); one play after it keeps the episode watched (10, and
			-- the unanchored local-abc-4).
			(1, 'p', 'episode-tvdb-1-1-9', TRUE, '2026-01-01'),
			(1, 'p', 'episode-tvdb-1-1-9', TRUE, '2026-01-15'),
			(1, 'p', 'episode-tvdb-1-1-10', TRUE, '2026-01-01'),
			(1, 'p', 'episode-tvdb-1-1-10', TRUE, '2026-03-01'),
			(1, 'p', 'episode-tvdb-1-1-11', TRUE, '2026-01-01'),
			(1, 'p', 'episode-tvdb-1-1-11', TRUE, '2026-02-01'),
			(1, 'p', 'local-abc-4', TRUE, '2026-01-01'),
			(1, 'p', 'local-abc-4', TRUE, '2026-03-01');
		INSERT INTO user_history_hidden_items VALUES
			(1, 'p', 'episode-tvdb-1-1-4', '2026-02-01'),
			(1, 'p', 'episode-tvdb-1-1-5', '2026-02-01'),
			(1, 'p', 'episode-tvdb-1-1-9', '2026-02-01'),
			(1, 'p', 'episode-tvdb-1-1-10', '2026-02-01'),
			(1, 'p', 'episode-tvdb-1-1-11', '2026-02-01'),
			(1, 'p', 'local-abc-4', '2026-02-01');
		ANALYZE episodes; ANALYZE episode_libraries; ANALYZE user_watch_progress;
		ANALYZE user_history_hidden_items; ANALYZE user_watch_history;
`

// Membership, not the presence of a file, drives the watch badges. Even a
// very long schedule with a few such links should need few membership probes.
func TestSparseSeriesWatchCountsDB(t *testing.T) {
	cfg := testPool(t).Config()
	cfg.MaxConns = 1
	capture := &rollupCapture{match: "WITH series AS MATERIALIZED"}
	cfg.ConnConfig.Tracer = capture
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if _, err := pool.Exec(t.Context(), seriesKeyRangeFixtureSQL+`
		INSERT INTO episodes SELECT 'id-' || lpad(n::text, 5, '0'), 'local-sparse', 1, n
			FROM generate_series(1, 4000) n;
		INSERT INTO episodes VALUES ('id-00010-other', 'other', 1, 1);
		INSERT INTO episode_libraries VALUES
			('id-00001', 1), ('id-00001', 2), ('id-00010-other', 1), ('id-04000', 1);
		INSERT INTO user_watch_progress VALUES (1, 'p', 'id-04000', 45, FALSE, now());
		INSERT INTO user_watch_history VALUES (1, 'p', 'id-00001', TRUE, now());
		ANALYZE episodes; ANALYZE episode_libraries;`); err != nil {
		t.Fatal(err)
	}
	got, err := newStore(pool, 1).SeriesEpisodeWatchCounts(t.Context(), "p", []string{"local-sparse", "local-abc"})
	want := userstore.SeriesWatchCounts{TotalEpisodes: 2, WatchedCount: 1, InProgressCount: 1}
	if err != nil || got["local-sparse"] != want {
		t.Fatalf("sparse watch counts = %+v, %v, want %+v", got, err, want)
	}
	_, plan := explainGenericRollup(t, pool, capture.statements[0])
	var rows float64
	var countEpisodes func(rollupPlanNode)
	countEpisodes = func(n rollupPlanNode) {
		if n.Relation == "episodes" {
			rows += (n.Rows + n.FilterRows) * n.Loops
		}
		for _, child := range n.Children {
			countEpisodes(child)
		}
	}
	countEpisodes(plan)
	if rows > 512 {
		t.Fatalf("read %.0f episode rows for two series with six available episodes", rows)
	}
}

// A page of series reads the profile's rows by each series' key range rather
// than walking every episode. Its counts must match the per-episode rollup of
// each series, including the cases the key ranges split apart: hidden progress
// and history, rewatches on either side of a hide cutoff, history-only
// completion, unavailable episodes, an episode whose
// ID carries another series' anchor, and series whose episode IDs carry no
// anchor at all. Its generic plan must read progress by primary-key range, not
// through the completed-progress index or the profile's other rows.
func TestSeriesWatchCountsReadsProgressByKeyRangeDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	// One connection keeps the temporary tables below in scope.
	cfg.MaxConns = 1
	capture := &rollupCapture{match: "WITH series AS MATERIALIZED"}
	cfg.ConnConfig.Tracer = capture
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if _, err := pool.Exec(t.Context(), seriesKeyRangeFixtureSQL); err != nil {
		t.Fatal(err)
	}
	store := newStore(pool, 1)
	ids := []string{"series-tvdb-1", "series-tvdb-10", "local-abc", "series-tvdb-2"}
	got, err := store.SeriesEpisodeWatchCounts(t.Context(), "p", ids)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]userstore.SeriesWatchCounts{
		"series-tvdb-1":  {TotalEpisodes: 20, WatchedCount: 4, InProgressCount: 2},
		"series-tvdb-10": {TotalEpisodes: 6, WatchedCount: 2},
		"local-abc":      {TotalEpisodes: 4, WatchedCount: 3, InProgressCount: 1},
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("page of series = %+v, want %+v", got, want)
	}
	// One series alone takes the per-episode rollup.
	for _, id := range ids {
		one, err := store.SeriesEpisodeWatchCounts(t.Context(), "p", []string{id})
		if err != nil {
			t.Fatal(err)
		}
		if one[id] != got[id] {
			t.Errorf("%s: page counts %+v, per-episode rollup %+v", id, got[id], one[id])
		}
	}

	if len(capture.statements) != 1 {
		t.Fatalf("captured %d series pages, want 1", len(capture.statements))
	}
	raw, plan := explainGenericRollup(t, pool, capture.statements[0])
	// Allow four scans per series and a membership check for each of the
	// six unanchored episodes. A lookup per anchored episode exceeds this.
	if scans := plan.episodeScans(); scans > float64(4*len(ids)+6) {
		t.Fatalf("generic plan ran %.0f episode and membership scans for %d series\n%s", scans, len(ids), raw)
	}
	indexes, rows := plan.progressReads()
	for _, index := range indexes {
		if index != "user_watch_progress_pkey" {
			t.Fatalf("progress read through %q, want user_watch_progress_pkey\n%s", index, raw)
		}
	}
	// The profile has nine progress rows in these series and their
	// unanchored episodes; its 10,000 others must stay unread.
	if rows > 20 {
		t.Fatalf("generic plan read %.0f progress rows; want only the requested series' rows\n%s", rows, raw)
	}
}

// A sync that pages through every title must not sort the whole profile on
// each read. Several updates can land in one second, in the opposite order to
// their IDs, and an import can give every row the same second.
func TestProgressPageReadBudgetDB(t *testing.T) {
	ctx := t.Context()
	config := testPool(t).Config()
	config.MaxConns = 1 // The temporary tables and read counters belong to this connection.
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if _, err := pool.Exec(ctx, `
		SET TIME ZONE 'America/New_York';
		SET plan_cache_mode = force_generic_plan;
		CREATE TEMP TABLE user_watch_progress (LIKE public.user_watch_progress INCLUDING ALL);
		CREATE TEMP TABLE user_history_hidden_items (LIKE public.user_history_hidden_items INCLUDING ALL);
		INSERT INTO user_watch_progress (user_id,profile_id,media_item_id,completed,position_seconds,updated_at)
			SELECT 1,'p','item-' || n, n % 2 = 0, abs(n % 2),
				'2026-11-01 06:00:00Z'::timestamptz + n * interval '1 second'
			FROM generate_series(-2000,2000) n WHERE n <> 0;
		INSERT INTO user_watch_progress (user_id,profile_id,media_item_id,completed,position_seconds,updated_at) VALUES
			(1,'p','e',true, 10,'2026-11-01 06:00:00.1Z'),
			(1,'p','d',false,20,'2026-11-01 06:00:00.2Z'),
			(1,'p','c',true,  0,'2026-11-01 06:00:00.3Z'),
			(1,'p','b',false, 0,'2026-11-01 06:00:00.4Z'),
			(1,'p','a',true, 30,'2026-11-01 06:00:00.5Z');
		INSERT INTO user_watch_progress (user_id,profile_id,media_item_id,updated_at)
			SELECT 1,'import','item-' || n,'2026-11-01 06:00:00Z' FROM generate_series(1000,3000) n;
		-- A mark unwatched hides e's progress.
		INSERT INTO user_history_hidden_items (user_id,profile_id,media_item_id,hidden_before,removed_before)
			VALUES (1,'p','e','2026-11-01 06:00:00.1Z','2026-11-01 05:59:59Z');
		ANALYZE user_watch_progress, user_history_hidden_items;`); err != nil {
		t.Fatal(err)
	}
	reads := func() (n int) {
		t.Helper()
		if _, err := pool.Exec(ctx, `SELECT pg_stat_force_next_flush()`); err != nil {
			t.Fatal(err)
		}
		if err := pool.QueryRow(ctx, `SELECT sum(t.seq_tup_read + (SELECT sum(idx_tup_read) FROM pg_stat_user_indexes i WHERE i.relid=t.relid))
			FROM pg_stat_user_tables t WHERE t.relid = 'user_watch_progress'::regclass`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	store := newStore(pool, 1)
	const second = "2026-11-01T01:00:00-05:00"
	before := reads()
	for _, tc := range []struct {
		profile string
		status  string
		after   *userstore.ProgressKey
		want    []string
	}{
		{"p", "", nil, []string{"item-2000", "item-1999"}},
		{"p", "", &userstore.ProgressKey{UpdatedAt: second, MediaItemID: "z"}, []string{"d", "c"}},
		{"p", "", &userstore.ProgressKey{UpdatedAt: second, MediaItemID: "c"}, []string{"b", "a"}},
		{"p", "completed", &userstore.ProgressKey{UpdatedAt: second, MediaItemID: "z"}, []string{"c", "a"}},
		{"p", "in_progress", &userstore.ProgressKey{UpdatedAt: second, MediaItemID: "z"}, []string{"d", "a"}},
		{"import", "", &userstore.ProgressKey{UpdatedAt: second, MediaItemID: "item-2000"}, []string{"item-1999", "item-1998"}},
	} {
		rows, err := store.ListProgressPage(ctx, tc.profile, tc.status, tc.after, 2)
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != 2 || rows[0].MediaItemID != tc.want[0] || rows[1].MediaItemID != tc.want[1] {
			t.Fatalf("%s progress %q after %+v = %+v, want %v", tc.profile, tc.status, tc.after, rows, tc.want)
		}
	}
	// Rows hidden or filtered out on the way are read too.
	if got := reads() - before; got <= 0 || got > 50 {
		t.Fatalf("six two-row pages read %d rows, want at most 50", got)
	}
}
