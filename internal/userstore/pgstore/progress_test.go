package pgstore

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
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

func (n rollupPlanNode) historyRows() float64 {
	var rows float64
	if n.Relation == "user_watch_history" {
		rows = n.Rows * n.Loops
	}
	for _, child := range n.Children {
		rows += child.historyRows()
	}
	return rows
}

// A one-series rollup runs on a generic plan, which prices the completed
// history check for the average profile. It must still look up each episode's
// history rather than hash the whole history of a profile that watched far
// more than the average.
func TestOneSeriesWatchCountsLooksUpHistoryPerEpisode(t *testing.T) {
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
	capture := &rollupCapture{match: "e.series_id = $3"}
	cfg.ConnConfig.Tracer = capture
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	const episodeCount = 200
	if _, err := pool.Exec(t.Context(), `
		CREATE TEMP TABLE episodes (content_id text PRIMARY KEY, series_id text, season_number integer, episode_number integer);
		CREATE INDEX ON episodes (series_id, season_number, episode_number);
		CREATE TEMP TABLE episode_libraries (episode_id text, media_folder_id integer, PRIMARY KEY (episode_id, media_folder_id));
		CREATE TEMP TABLE user_watch_progress (user_id integer, profile_id text, media_item_id text,
			position_seconds double precision, completed boolean, updated_at timestamptz,
			PRIMARY KEY (user_id, profile_id, media_item_id));
		CREATE TEMP TABLE user_history_hidden_items (user_id integer, profile_id text, media_item_id text,
			hidden_before timestamptz, PRIMARY KEY (user_id, profile_id, media_item_id));
		CREATE TEMP TABLE user_watch_history (user_id integer, profile_id text, media_item_id text, completed boolean, watched_at timestamptz);
		CREATE INDEX ON user_watch_history (user_id, profile_id, media_item_id, watched_at DESC) WHERE completed;
		-- Twenty series of 200 episodes in seasons of 100.
		INSERT INTO episodes SELECT 'episode-' || n, 'series-' || (1 + (n - 1) / 200), 1 + (n - 1) / 100, n FROM generate_series(1, 4000) n;
		INSERT INTO episode_libraries SELECT content_id, 1 FROM episodes;
		-- A hundred profiles watched 200 titles each. The heavy profile
		-- watched 20,000 other titles and the first 40 episodes of series-1,
		-- and hid some titles.
		INSERT INTO user_watch_history SELECT 1, 'light-' || p, 'movie-' || n, TRUE, now() FROM generate_series(1, 100) p, generate_series(1, 200) n;
		INSERT INTO user_watch_history SELECT 1, 'heavy', 'movie-' || n, TRUE, now() FROM generate_series(1, 20000) n;
		INSERT INTO user_watch_history SELECT 1, 'heavy', 'episode-' || n, TRUE, now() FROM generate_series(1, 40) n;
		INSERT INTO user_history_hidden_items SELECT 1, 'heavy', 'movie-' || n, now() - interval '1 day' FROM generate_series(1, 700) n;
		INSERT INTO user_watch_progress VALUES (1, 'heavy', 'episode-41', 60, FALSE, now());
		ANALYZE episodes; ANALYZE episode_libraries; ANALYZE user_watch_progress;
		ANALYZE user_history_hidden_items; ANALYZE user_watch_history;
	`); err != nil {
		t.Fatal(err)
	}
	store := newStore(pool, 1)
	want := userstore.SeriesWatchCounts{TotalEpisodes: episodeCount, WatchedCount: 40, InProgressCount: 1}
	series, err := store.SeriesEpisodeWatchCounts(t.Context(), "heavy", []string{"series-1"})
	if err != nil || series["series-1"] != want {
		t.Fatalf("one series = %+v, err %v; want %+v", series, err, want)
	}
	page, err := store.SeriesEpisodeWatchCounts(t.Context(), "heavy", []string{"series-1", "series-2"})
	if err != nil || page["series-1"] != want {
		t.Fatalf("series on a page = %+v, err %v; want %+v", page, err, want)
	}
	seasons, err := store.SeriesSeasonWatchCounts(t.Context(), "heavy", "series-1")
	if err != nil {
		t.Fatal(err)
	}
	wantSeasons := map[int]userstore.SeriesWatchCounts{
		1: {TotalEpisodes: 100, WatchedCount: 40, InProgressCount: 1},
		2: {TotalEpisodes: 100},
	}
	if fmt.Sprint(seasons) != fmt.Sprint(wantSeasons) {
		t.Fatalf("seasons = %+v, want %+v", seasons, wantSeasons)
	}
	if len(capture.statements) != 2 {
		t.Fatalf("captured %d one-series rollups, want 2", len(capture.statements))
	}

	for _, statement := range capture.statements {
		raw, plan := explainGenericRollup(t, pool, statement)
		if rows := plan.historyRows(); rows > episodeCount {
			t.Fatalf("generic plan read %.0f history rows for %d episodes; want at most one per episode\n%s", rows, episodeCount, raw)
		}
	}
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

func progressTempPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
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
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// TestPostgresSeriesLatestViewedAtDB checks that a series is dated by the
// latest visible finished play of any of its episodes, from history or a
// completed progress row, in one grouped query (#4638), and that
// SeriesPlayCounts adds up the same plays, counting an episode's completed
// progress row only when it has no visible completed history.
func TestPostgresSeriesLatestViewedAtDB(t *testing.T) {
	pool := progressTempPool(t)
	if _, err := pool.Exec(t.Context(), `
		CREATE TEMP TABLE episodes (content_id text PRIMARY KEY, series_id text);
		CREATE TEMP TABLE user_watch_progress (user_id integer, profile_id text, media_item_id text,
			position_seconds double precision, completed boolean, updated_at timestamptz,
			PRIMARY KEY (user_id, profile_id, media_item_id));
		CREATE TEMP TABLE user_history_hidden_items (user_id integer, profile_id text, media_item_id text,
			hidden_before timestamptz, PRIMARY KEY (user_id, profile_id, media_item_id));
		CREATE TEMP TABLE user_watch_history (user_id integer, profile_id text, media_item_id text, completed boolean, watched_at timestamptz);
		INSERT INTO episodes VALUES
			('history-e1', 'series-history'), ('history-e2', 'series-history'),
			('progress-e1', 'series-progress'), ('progress-e2', 'series-progress'),
			('hidden-e1', 'series-hidden'),
			('unfinished-e1', 'series-unfinished');
		INSERT INTO user_watch_history VALUES
			(1, 'p', 'history-e1', TRUE, '2026-05-26T10:00:00Z'),
			(1, 'p', 'history-e1', TRUE, '2026-05-27T10:00:00Z'),
			(1, 'p', 'history-e2', TRUE, '2026-05-28T10:00:00Z'),
			(1, 'p', 'history-e2', FALSE, '2026-05-30T10:00:00Z'),
			(1, 'other', 'progress-e1', TRUE, '2026-06-01T10:00:00Z'),
			(1, 'p', 'progress-e2', TRUE, '2026-05-20T10:00:00Z'),
			(1, 'p', 'hidden-e1', TRUE, '2026-05-20T10:00:00Z');
		INSERT INTO user_watch_progress VALUES
			(1, 'p', 'progress-e1', 1500, TRUE, '2026-05-29T18:30:00Z'),
			(1, 'p', 'progress-e2', 1500, TRUE, '2026-05-22T10:00:00Z'),
			(1, 'p', 'history-e1', 1500, TRUE, '2026-05-27T10:00:00Z'),
			(1, 'p', 'unfinished-e1', 300, FALSE, '2026-05-29T19:00:00Z'),
			(1, 'p', 'hidden-e1', 1500, TRUE, '2026-05-21T00:00:00Z');
		INSERT INTO user_history_hidden_items VALUES
			(1, 'p', 'hidden-e1', '2026-05-21T00:00:00Z'),
			(1, 'p', 'progress-e2', '2026-05-21T00:00:00Z');
	`); err != nil {
		t.Fatal(err)
	}
	series := []string{"series-history", "series-progress", "series-hidden", "series-unfinished", "series-missing"}
	got, err := newStore(pool, 1).SeriesLatestViewedAt(t.Context(), "p", series)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"series-history":  "2026-05-28T10:00:00Z",
		"series-progress": "2026-05-29T18:30:00Z",
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("SeriesLatestViewedAt = %v, want %v", got, want)
	}
	plays, err := newStore(pool, 1).SeriesPlayCounts(t.Context(), "p", series)
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]int{"series-history": 3, "series-progress": 2}; !maps.Equal(plays, want) {
		t.Fatalf("SeriesPlayCounts = %v, want %v", plays, want)
	}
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

// seriesKeyRangeFixtureSQL builds the series page of
// TestSeriesWatchCountsReadsProgressByKeyRangeDB in temporary tables that
// mirror the migrated columns' collation and indexes.
const seriesKeyRangeFixtureSQL = `
		CREATE TEMP TABLE episodes (content_id text COLLATE "C" PRIMARY KEY, series_id text COLLATE "C",
			season_number integer, episode_number integer);
		CREATE INDEX ON episodes (series_id, season_number, episode_number);
		CREATE INDEX ON episodes (series_id) INCLUDE (content_id)
			WHERE NOT starts_with(content_id, 'episode-' || substr(series_id, 8) || '-');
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

// A batch mark gives all episodes the same timestamp. Offset pages must
// break those ties in the same order as the unfiltered progress list.
func TestPostgresFilteredProgressTiesDB(t *testing.T) {
	ctx := t.Context()
	pool := progressTempPool(t)
	if _, err := pool.Exec(ctx, `
		CREATE TEMP TABLE episodes (content_id text PRIMARY KEY);
		CREATE TEMP TABLE user_watch_progress (LIKE user_watch_progress INCLUDING DEFAULTS);
		CREATE TEMP TABLE user_history_hidden_items (LIKE user_history_hidden_items);
		INSERT INTO episodes SELECT 'ep-' || n FROM generate_series(101,105) n;
		INSERT INTO user_watch_progress (user_id, profile_id, media_item_id, completed, updated_at)
		SELECT 1, 'p', content_id, true, now() FROM episodes ORDER BY content_id DESC;
	`); err != nil {
		t.Fatal(err)
	}
	store := newStore(pool, 1)
	var got []string
	for offset := 0; offset < 5; offset += 2 {
		page, err := store.ListProgressFiltered(ctx, "p", "completed", []string{"episode"}, nil, 2, offset)
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range page {
			got = append(got, row.MediaItemID)
		}
	}
	if want := []string{"ep-101", "ep-102", "ep-103", "ep-104", "ep-105"}; !slices.Equal(got, want) {
		t.Fatalf("filtered pages = %v, want %v", got, want)
	}
}
