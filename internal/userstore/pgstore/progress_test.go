package pgstore

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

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

// Walking a history page by page returns every visible play once, newest
// second first and by ID within a second. The plays share seconds across page
// edges, sit less than a second apart, and include removed ones.
func TestListHistoryPageWalksEveryVisiblePlayDB(t *testing.T) {
	pool := testPool(t)
	ctx := t.Context()
	userID := seedTestUser(t, pool, "history-page")
	store := newStore(pool, userID)
	if err := store.CreateProfile(ctx, userstore.Profile{ID: "p1", Name: "Viewer"}); err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, 1, 5, 12, 0, 0, 0, time.UTC)
	// A removal deletes the plays it finds, so it comes first: the listing must
	// hide the ones a restore or an older version left behind.
	if err := store.RemoveHistoryItems(ctx, "p1", []string{"removed"}, base.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	var want []string
	for i := range 60 {
		// Seven plays to a second, out of ID order, at mixed fractions.
		second, item := i/7, "kept"
		at := base.Add(time.Duration(second)*time.Second + time.Duration(i*37%10)*100*time.Millisecond)
		id := fmt.Sprintf("%02d-play-%02d", second, i*17%60)
		if i%5 == 0 {
			item = "removed"
		} else {
			want = append(want, id)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO user_watch_history (id, user_id, profile_id, media_item_id, watched_at, duration_seconds)
			VALUES ($1, $2, 'p1', $3, $4, 60)`, id, userID, item, at); err != nil {
			t.Fatal(err)
		}
	}
	// IDs start with their second, so listing order is reverse ID order.
	slices.Sort(want)
	slices.Reverse(want)
	for _, limit := range []int{1, 3, 10, 200} {
		var got []string
		var after *userstore.HistoryKey
		for range len(want) + 1 {
			page, err := store.ListHistoryPage(ctx, "p1", after, limit)
			if err != nil {
				t.Fatal(err)
			}
			for _, e := range page {
				got = append(got, e.ID)
				after = &userstore.HistoryKey{WatchedAt: e.WatchedAt, ID: e.ID}
			}
			if len(page) == 0 {
				break
			}
		}
		if !slices.Equal(got, want) {
			t.Errorf("pages of %d = %v\nwant %v", limit, got, want)
		}
	}
}

// A page reads its own plays and looks up their hidden items by key, at the
// start of a long history and far down. The session asks for generic plans, as
// a connection settles on after a few pages, and one made for the first few
// plays must not serve the pages after many more arrive.
func TestListHistoryPageReadsOnlyThePageDB(t *testing.T) {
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
	if _, err := pool.Exec(t.Context(), `
		CREATE TEMP TABLE user_watch_history (LIKE public.user_watch_history INCLUDING ALL);
		CREATE TEMP TABLE user_history_hidden_items (LIKE public.user_history_hidden_items INCLUDING ALL);
		SET plan_cache_mode = force_generic_plan`); err != nil {
		t.Fatal(err)
	}
	rowsRead := func() (rows int64) {
		t.Helper()
		if _, err := pool.Exec(t.Context(), `SELECT pg_stat_force_next_flush()`); err != nil {
			t.Fatal(err)
		}
		if err := pool.QueryRow(t.Context(), `SELECT sum(seq_tup_read + idx_tup_fetch)::bigint FROM pg_stat_user_tables
			WHERE relid IN ('user_watch_history'::regclass, 'user_history_hidden_items'::regclass)`).Scan(&rows); err != nil {
			t.Fatal(err)
		}
		return rows
	}
	store := newStore(pool, 1)
	const limit = 200
	// p3's 5,000 plays are older than the other profiles', all in date order.
	const addPlays = `INSERT INTO user_watch_history (id, user_id, profile_id, media_item_id, watched_at, duration_seconds)
		SELECT p || '-' || n, 1, 'p' || p, 'movie-' || n, '2026-01-01 00:00:00+00'::timestamptz - (p * 5000 + n) * interval '1 hour', 60
		FROM generate_series(0, 3) p, generate_series(1, 5000) n WHERE (p = 3 AND n > 4940) = %t ORDER BY p DESC, n DESC;`
	const analyze = `ANALYZE user_watch_history; ANALYZE user_history_hidden_items;`
	for _, step := range []struct{ name, sql string }{
		{"first plays", fmt.Sprintf(addPlays, true) + analyze},
		{"many more plays", fmt.Sprintf(addPlays, false)},
		{"statistics catch up", analyze},
		{"items hidden", `INSERT INTO user_history_hidden_items (user_id, profile_id, media_item_id, removed_before)
			SELECT 1, 'p3', 'movie-' || n, '-infinity' FROM generate_series(1, 1000) n`},
		{"mostly p3's plays, stored in no order", `CREATE TEMP TABLE plays AS TABLE user_watch_history;
			TRUNCATE user_watch_history, user_history_hidden_items;
			INSERT INTO user_watch_history SELECT * FROM plays WHERE profile_id = 'p3' OR substr(id, 3)::int <= 300 ORDER BY md5(id);` + analyze},
	} {
		if _, err := pool.Exec(t.Context(), step.sql); err != nil {
			t.Fatal(err)
		}
		// The first page, one half-way and the last, which has 40 plays.
		for _, after := range []*userstore.HistoryKey{nil, {WatchedAt: "2024-01-02T20:00:00Z"}, {WatchedAt: "2023-09-22T08:00:00Z"}} {
			before := rowsRead()
			if page, err := store.ListHistoryPage(t.Context(), "p3", after, limit); err != nil || len(page) < 40 {
				t.Fatalf("%s: page after %v = %d plays, err %v", step.name, after, len(page), err)
			}
			// Each play once to find where the page ends and once to read it,
			// with its hidden item each time.
			if rows := rowsRead() - before; rows < 40 || rows > 5*limit {
				t.Errorf("%s: page after %v read %d rows, want 40 to %d", step.name, after, rows, 5*limit)
			}
		}
	}
}
