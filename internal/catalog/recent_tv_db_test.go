package catalog

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// The home row's newest TV cards cost one round trip per statement once the
// connection has prepared them: the JIT guard rides in the cutoff's and the
// window's batches, and the first window answers without the full query.
func TestRecentTVListNewestRoundTrips(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	// One connection, so the repeated read below reuses its prepared statements.
	cfg.MaxConns = 1
	var writes atomic.Int64
	countServerWrites(cfg, &writes)
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("connect test database: %v", err)
	}
	t.Cleanup(pool.Close)

	prefix := fmt.Sprintf("recent-tv-round-trips-%d", time.Now().UnixNano())
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	var folder int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('series', $1, true) RETURNING id`, prefix).Scan(&folder); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = pool.Exec(ctx, `DELETE FROM media_items WHERE content_id LIKE $1`, prefix+"%")
		_, _ = pool.Exec(ctx, `DELETE FROM media_folders WHERE id = $1`, folder)
	})
	// Twelve shows with one arrival each fill the limit-2 first window (12 rows).
	base := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	for i := range 12 {
		series, episode := fmt.Sprintf("%s-s%02d", prefix, i), fmt.Sprintf("%s-s%02d-e1", prefix, i)
		at := base.Add(time.Duration(i) * time.Hour)
		exec(`INSERT INTO media_items (content_id, type, title, status, genres) VALUES ($1, 'series', $1, 'matched', '{}')`, series)
		exec(`INSERT INTO media_item_libraries (content_id, media_folder_id, first_seen_at) VALUES ($1, $2, $3)`, series, folder, at)
		exec(`INSERT INTO episodes (content_id, series_id, season_number, episode_number, title) VALUES ($1, $2, 1, 1, 'Episode')`, episode, series)
		exec(`INSERT INTO episode_libraries (episode_id, media_folder_id, first_seen_at) VALUES ($1, $2, $3)`, episode, folder, at)
		exec(`INSERT INTO media_files (episode_id, media_folder_id, file_path) VALUES ($1, $2, $3)`, episode, folder, "/"+episode)
	}

	repo := NewRecentTVRepository(pool)
	full, _, _, err := repo.List(ctx, RecentTVQuery{LibraryIDs: []int{folder}, Limit: 3, UniqueTargets: true, SkipTotal: true})
	if err != nil {
		t.Fatal(err)
	}
	q := RecentTVQuery{LibraryIDs: []int{folder}, Limit: 2}
	if _, _, err := repo.ListNewest(ctx, q); err != nil {
		t.Fatal(err)
	}
	writes.Store(0)
	got, hasMore, err := repo.ListNewest(ctx, q)
	if err != nil {
		t.Fatal(err)
	}
	if n := writes.Load(); n != 2 {
		t.Fatalf("ListNewest took %d round trips on a warm connection, want 2: the cutoff and one window", n)
	}
	if !reflect.DeepEqual(got, full[:2]) || !hasMore {
		t.Fatalf("ListNewest = %+v (more %v), want %+v (more true)", got, hasMore, full[:2])
	}
}

// recentTVWindowCapture keeps the last ListNewest window statement, which
// rides in a batch with the JIT guard.
type recentTVWindowCapture struct {
	query string
	args  []any
}

func (*recentTVWindowCapture) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	return ctx
}
func (*recentTVWindowCapture) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}
func (*recentTVWindowCapture) TraceBatchStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceBatchStartData) context.Context {
	return ctx
}
func (c *recentTVWindowCapture) TraceBatchQuery(_ context.Context, _ *pgx.Conn, data pgx.TraceBatchQueryData) {
	if strings.Contains(data.SQL, "raw_event_keys") {
		c.query, c.args = data.SQL, slices.Clone(data.Args)
	}
}
func (*recentTVWindowCapture) TraceBatchEnd(context.Context, *pgx.Conn, pgx.TraceBatchEndData) {}

// A window reads the arrivals near its cutoff, not every episode of each show
// that has one: a daily show's years of history cost nothing when it gets a
// new episode. Its targets still match the full query for every window, also
// when a show's import chain started long before the cutoff.
func TestRecentTVListNewestReadsRecentArrivalsOnly(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	capture := &recentTVWindowCapture{}
	cfg.ConnConfig.Tracer = capture
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("connect test database: %v", err)
	}
	t.Cleanup(pool.Close)

	prefix := fmt.Sprintf("recent-tv-history-%d", time.Now().UnixNano())
	var folder int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('series', $1, true) RETURNING id`, prefix).Scan(&folder); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = pool.Exec(ctx, `DELETE FROM media_items WHERE content_id LIKE $1`, prefix+"%")
		_, _ = pool.Exec(ctx, `DELETE FROM media_folders WHERE id = $1`, folder)
	})
	now := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	seed := func(name string, arrivals []time.Time) {
		t.Helper()
		seedRecentTVShow(t, pool, folder, prefix+"-"+name, arrivals)
	}
	every := func(count int, last time.Time, step time.Duration) []time.Time {
		times := make([]time.Time, count)
		for i := range times {
			times[i] = last.Add(-time.Duration(count-1-i) * step)
		}
		return times
	}
	// A daily show with 1,500 episodes, the newest ten minutes ago.
	seed("daily", every(1500, now.Add(-10*time.Minute), 24*time.Hour))
	// An import chain of one episode an hour for 40 hours: windows cut it
	// both within a day of its start and further from it.
	seed("chain", every(40, now.Add(-time.Hour), time.Hour))
	// A season pack, and single arrivals that fill the newest windows.
	seed("pack", every(6, now.Add(-125*time.Minute), 5*time.Minute))
	for i := range 6 {
		seed(fmt.Sprintf("single-%d", i), []time.Time{now.Add(-time.Duration(i) * 20 * time.Minute)})
	}
	if _, err := pool.Exec(ctx, `ANALYZE episodes; ANALYZE episode_libraries; ANALYZE media_files`); err != nil {
		t.Fatal(err)
	}

	repo := NewRecentTVRepository(pool)
	full, _, _, err := repo.List(ctx, RecentTVQuery{LibraryIDs: []int{folder}, Limit: 100, UniqueTargets: true, SkipTotal: true})
	if err != nil {
		t.Fatal(err)
	}
	for limit := 1; limit <= 9; limit++ {
		got, hasMore, err := repo.ListNewest(ctx, RecentTVQuery{LibraryIDs: []int{folder}, Limit: limit})
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, full[:limit]) || !hasMore {
			t.Fatalf("limit %d: ListNewest = %+v (more %v), want %+v (more true)", limit, got, hasMore, full[:limit])
		}
	}

	capture.query = ""
	if _, _, err := repo.ListNewest(ctx, RecentTVQuery{LibraryIDs: []int{folder}, Limit: 2}); err != nil {
		t.Fatal(err)
	}
	if capture.query == "" {
		t.Fatal("ListNewest sent no window statement")
	}
	var raw []byte
	if err := pool.QueryRow(ctx, "EXPLAIN (ANALYZE, FORMAT JSON) "+capture.query, capture.args...).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var plans []struct {
		Plan recentTVPlanNode `json:"Plan"`
	}
	if err := json.Unmarshal(raw, &plans); err != nil || len(plans) != 1 {
		t.Fatalf("decode plan: %v (%d plans)", err, len(plans))
	}
	// Count the arrivals grouped into events rather than the rows each scan
	// reads: on tables this small the planner may scan a whole table anyway.
	events := plans[0].Plan.find("CTE raw_event_keys")
	if events == nil || len(events.Children) == 0 {
		t.Fatalf("no raw_event_keys step in the plan\n%s", raw)
	}
	if grouped := events.Children[0].Rows; grouped > 100 {
		t.Fatalf("the limit-2 window grouped %.0f arrivals, want at most 100: it should not read the daily show's history\n%s", grouped, raw)
	}
}

// seedRecentTVShow adds a show in folder whose episode n (1-based) arrived,
// with a present file, at arrivals[n-1].
func seedRecentTVShow(t *testing.T, pool *pgxpool.Pool, folder int, series string, arrivals []time.Time) {
	t.Helper()
	ctx := t.Context()
	if _, err := pool.Exec(ctx, `INSERT INTO media_items (content_id, type, title, status, genres) VALUES ($1, 'series', $1, 'matched', '{}')`, series); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO media_item_libraries (content_id, media_folder_id, first_seen_at) VALUES ($1, $2, $3)`, series, folder, arrivals[0]); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		WITH arrivals AS (
			SELECT $1 || '-e' || lpad(n::text, 5, '0') AS episode, n, at
			FROM unnest($3::timestamptz[]) WITH ORDINALITY AS a(at, n)
		), episodes_added AS (
			INSERT INTO episodes (content_id, series_id, season_number, episode_number, title)
			SELECT episode, $1, 1, n, 'Episode' FROM arrivals
			RETURNING content_id
		), libraries_added AS (
			INSERT INTO episode_libraries (episode_id, media_folder_id, first_seen_at)
			SELECT a.episode, $2, a.at FROM arrivals a JOIN episodes_added e ON e.content_id = a.episode
			RETURNING episode_id
		)
		INSERT INTO media_files (episode_id, media_folder_id, file_path)
		SELECT episode_id, $2, '/' || episode_id FROM libraries_added`, series, folder, arrivals); err != nil {
		t.Fatal(err)
	}
}

type recentTVPlanNode struct {
	SubplanName string             `json:"Subplan Name"`
	Rows        float64            `json:"Actual Rows"`
	Children    []recentTVPlanNode `json:"Plans"`
}

func (n *recentTVPlanNode) find(subplan string) *recentTVPlanNode {
	if n.SubplanName == subplan {
		return n
	}
	for i := range n.Children {
		if found := n.Children[i].find(subplan); found != nil {
			return found
		}
	}
	return nil
}
