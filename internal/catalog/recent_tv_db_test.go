package catalog

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestRecentTVSectionUniqueCardsDB(t *testing.T) {
	ctx := t.Context()
	pool := newTestPool(t)
	series := fmt.Sprintf("recent-tv-section-%d", time.Now().UnixNano())
	var folder int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('series', $1, true) RETURNING id`, series).Scan(&folder); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = $1`, series)
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = $1`, folder)
	})

	// Two season imports share a series card. The standalone episodes
	// between and before the imports must keep their own positions.
	base := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	first, middle, second := base.Add(24*time.Hour), base.Add(36*time.Hour), base.Add(48*time.Hour)
	seedRecentTVShow(t, pool, folder, series, []time.Time{base, first, first, middle, second, second})
	batchEquivExec(t, pool, `UPDATE episodes SET season_number = 2 WHERE series_id = $1 AND episode_number >= 5`, series)

	resolver := NewCatalogResolver(NewBrowseRepository(pool), NewItemRepository(pool))
	section := catalogPageSection{Scope: "home", Config: json.RawMessage(fmt.Sprintf(`{"filter_library_id":%d}`, folder))}
	want := []struct {
		id, kind, play string
		at             time.Time
	}{
		{series, "series", series + "-e00005", second},
		{series + "-e00004", "episode", series + "-e00004", middle},
		{series + "-e00001", "episode", series + "-e00001", base},
	}
	check := func(req CatalogRequest, index int) *CatalogResult {
		t.Helper()
		req.Limit = 1
		page, handled, err := resolver.resolveRecentTVSectionSource(ctx, req, AccessFilter{}, section)
		if err != nil || !handled {
			t.Fatalf("index %d: handled=%v err=%v", index, handled, err)
		}
		more := index+1 < len(want)
		if page.HasMore != more || (page.Next != nil) != (req.CursorPaging && more) {
			t.Errorf("index %d: hasMore=%v next=%v", index, page.HasMore, page.Next)
		}
		if !req.SkipTotal && page.Total != len(want) {
			t.Errorf("index %d: total=%d, want %d", index, page.Total, len(want))
		}
		if index == len(want) {
			if len(page.Items) != 0 {
				t.Errorf("past end: got %d cards", len(page.Items))
			}
			return page
		}
		if len(page.Items) != 1 {
			t.Fatalf("index %d: got %d cards, want one", index, len(page.Items))
		}
		got, w := page.Items[0], want[index]
		if got.ContentID != w.id || got.Type != w.kind || got.PlayContentID != w.play || got.AddedAt == nil || !got.AddedAt.Equal(w.at) {
			t.Errorf("index %d: got %s %s play=%s added=%v, want %+v", index, got.Type, got.ContentID, got.PlayContentID, got.AddedAt, w)
		}
		return page
	}
	for _, prefix := range []string{"", "R"} {
		req := CatalogRequest{CursorPaging: true, NamePrefix: prefix}
		for i := range want {
			page := check(req, i)
			req.After, req.SnapshotAt = page.Next, &page.SnapshotAt
		}
	}
	check(CatalogRequest{CursorPaging: true, Seek: new(2)}, 2)
	check(CatalogRequest{CursorPaging: true, Seek: new(3)}, 3)
	check(CatalogRequest{Offset: 2, SkipTotal: true}, 2)
}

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
	cfg.MaxConns = 1
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	// Keep the catalog indexes but skip unrelated write triggers for the bulk import.
	if _, err := pool.Exec(ctx, `
		CREATE TEMP TABLE media_items (LIKE public.media_items INCLUDING ALL);
		CREATE TEMP TABLE media_item_libraries (LIKE public.media_item_libraries INCLUDING ALL);
		CREATE TEMP TABLE episodes (LIKE public.episodes INCLUDING ALL);
		CREATE TEMP TABLE episode_libraries (LIKE public.episode_libraries INCLUDING ALL);
		CREATE TEMP TABLE media_files (LIKE public.media_files INCLUDING ALL);
	`); err != nil {
		t.Fatal(err)
	}
	const folder = 1
	now := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	seed := func(name string, arrivals []time.Time) {
		t.Helper()
		seedRecentTVShow(t, pool, folder, name, arrivals)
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

	// Just after a bulk import the lookback starts at a floor inside the day:
	// the import chain's event starts before it, so the chain still reads its
	// whole history and keeps its event.
	cutoff, floor := now.Add(-3*time.Hour), now.Add(-270*time.Minute)
	floorQuery, floorArgs := buildRecentTVNewestQuery(RecentTVQuery{LibraryIDs: []int{folder}, Limit: 20}, cutoff, &floor)
	page := recentTVTargetRows{}
	if err := queryWithoutJIT(ctx, pool, floorQuery, floorArgs, page.scan); err != nil {
		t.Fatal(err)
	}
	var want []RecentTVTarget
	for _, target := range full {
		if !target.AddedAt.Before(cutoff) {
			want = append(want, target)
		}
	}
	if !reflect.DeepEqual(page.targets, want) {
		t.Fatalf("window with a lookback floor = %+v, want %+v", page.targets, want)
	}

	// A window whose cutoff, 90 minutes ago, has the daily show active.
	query, args := buildRecentTVNewestQuery(RecentTVQuery{LibraryIDs: []int{folder}, Limit: 2}, now.Add(-90*time.Minute), nil)
	var raw []byte
	if err := pool.QueryRow(ctx, "EXPLAIN (ANALYZE, FORMAT JSON) "+query, args...).Scan(&raw); err != nil {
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
		t.Fatalf("the window grouped %.0f arrivals, want at most 100: it should not read the daily show's history\n%s", grouped, raw)
	}

	// A 20-card row grows from 5,376 arrivals past the 8,192-row budget.
	// One import can fill the smaller window, or span every cutoff if its
	// episodes share a timestamp. Both should leave room for older cards.
	for _, bulk := range []struct {
		name     string
		arrivals []time.Time
	}{
		{"staggered", every(7000, now.Add(3*time.Hour), time.Second)},
		{"tied", every(8400, now.Add(6*time.Hour), 0)},
	} {
		seed(bulk.name, bulk.arrivals)
		q := RecentTVQuery{LibraryIDs: []int{folder}, Limit: 20}
		got, found, err := repo.listNewestBounded(ctx, q)
		if err != nil {
			t.Fatal(err)
		}
		if !found {
			t.Errorf("%s import forced a full library query despite enough distinct cards", bulk.name)
			continue
		}
		q.Limit++
		q.UniqueTargets, q.SkipTotal = true, true
		want, _, _, err := repo.List(ctx, q)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s import window = %+v, want %+v", bulk.name, got, want)
		}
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
