package catalog

import (
	"context"
	"fmt"
	"maps"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

// TestSupersededCutoffIgnoresInProgressMoviesPostgres pins that only episodes
// set the completed-walk cutoff: a movie left unfinished long ago can be
// superseded by nothing, and letting it pull the cutoff back made every
// Continue Watching load read the profile's whole recent completed history.
func TestSupersededCutoffIgnoresInProgressMoviesPostgres(t *testing.T) {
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
	cleanup := func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM episodes WHERE content_id LIKE 'cwcut-%'`)
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id LIKE 'cwcut-%'`)
	}
	cleanup()
	t.Cleanup(cleanup)
	if _, err := pool.Exec(ctx, `
 INSERT INTO media_items(content_id,type,title) VALUES
 ('cwcut-movie','movie','Movie'),
 ('cwcut-series','series','Series');
 INSERT INTO episodes(content_id,series_id,season_number,episode_number,title) VALUES
 ('cwcut-e1','cwcut-series',1,1,'One'),
 ('cwcut-e2','cwcut-series',1,2,'Two');`); err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	episodeAt := now.Add(-24 * time.Hour)
	entries := []userstore.WatchProgress{
		{MediaItemID: "cwcut-e1", UpdatedAt: episodeAt.Format(time.RFC3339)},
		{MediaItemID: "cwcut-movie", UpdatedAt: now.Add(-100 * 24 * time.Hour).Format(time.RFC3339)},
	}
	store := &stubSinceLister{stubProgressLister: stubProgressLister{entries: []userstore.WatchProgress{
		{MediaItemID: "cwcut-e2", UpdatedAt: now.Format(time.RFC3339)},
	}}}

	superseded, err := NewContinueWatchingProgressFilter(pool).SupersededEpisodeProgressIDs(ctx, store, 1, "p1", entries)
	if err != nil {
		t.Fatal(err)
	}
	if len(store.sinceAt) != 1 || !store.sinceAt[0].Equal(episodeAt) {
		t.Fatalf("completed walk cutoffs = %v, want the episode's %v", store.sinceAt, episodeAt)
	}
	if _, ok := superseded["cwcut-e1"]; !ok || len(superseded) != 1 {
		t.Fatalf("superseded = %v, want only cwcut-e1", superseded)
	}

	// With only a movie in progress there is nothing to supersede and no walk.
	store.sinceAt = nil
	superseded, err = NewContinueWatchingProgressFilter(pool).SupersededEpisodeProgressIDs(ctx, store, 1, "p1", entries[1:])
	if err != nil {
		t.Fatal(err)
	}
	if len(superseded) != 0 || len(store.sinceAt) != 0 {
		t.Fatalf("movie-only: superseded = %v, walks = %v; want none", superseded, store.sinceAt)
	}
}

type supersededQueryRecorder struct {
	mu   sync.Mutex
	sqls []string
}

func (r *supersededQueryRecorder) reset() {
	r.mu.Lock()
	r.sqls = nil
	r.mu.Unlock()
}

func (r *supersededQueryRecorder) snapshot() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, len(r.sqls))
	copy(out, r.sqls)
	return out
}

func (r *supersededQueryRecorder) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	r.mu.Lock()
	r.sqls = append(r.sqls, strings.Join(strings.Fields(data.SQL), " "))
	r.mu.Unlock()
	return ctx
}

func (*supersededQueryRecorder) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// listOnlyProgressStore strips CatalogProgressRelationStore and
// CompletedProgressSinceLister so callers exercise the offset-paged ListProgress
// fallback against the exact same committed rows.
type listOnlyProgressStore struct {
	inner ProgressLister
}

func (s listOnlyProgressStore) ListProgress(ctx context.Context, profileID, status string, limit, offset int) ([]userstore.WatchProgress, error) {
	return s.inner.ListProgress(ctx, profileID, status, limit, offset)
}

// forwardingRelationStore mimics a store decorator (like the notifications
// wrapper) that forwards CatalogProgressRelation to its backing store.
type forwardingRelationStore struct {
	inner userstore.UserStore
}

func (s forwardingRelationStore) ListProgress(ctx context.Context, profileID, status string, limit, offset int) ([]userstore.WatchProgress, error) {
	return s.inner.ListProgress(ctx, profileID, status, limit, offset)
}

func (s forwardingRelationStore) CatalogProgressRelation(pool *pgxpool.Pool, userID int, profileID string, firstArg int) (string, []any, bool) {
	if rel, ok := s.inner.(userstore.CatalogProgressRelationStore); ok {
		return rel.CatalogProgressRelation(pool, userID, profileID, firstArg)
	}
	return "", nil, false
}

// TestSupersededEpisodeProgressPostgresHeavyHistoryDB pins that a shared-pool
// PostgreSQL progress store resolves superseded episodes past the fallback
// path's 2,500-row completed-history cap in a single scoped query without
// scanning completed history.
func TestSupersededEpisodeProgressPostgresHeavyHistoryDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()

	recorder := &supersededQueryRecorder{}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("parse dsn: %v", err)
	}
	cfg.ConnConfig.Tracer = recorder
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("connect test database: %v", err)
	}
	t.Cleanup(pool.Close)

	separatePool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect separate test database pool: %v", err)
	}
	t.Cleanup(separatePool.Close)

	prefix := "cwheavy-" + uuid.NewString()[:8] + "-"
	var userID int
	if err := pool.QueryRow(ctx, `
		INSERT INTO users (username, email, password_hash, role, enabled)
		VALUES ($1, $2, '', 'user', TRUE)
		RETURNING id
	`, prefix+"user", prefix+"user@example.invalid").Scan(&userID); err != nil {
		t.Fatalf("seed user: %v", err)
	}
	t.Cleanup(func() {
		bg := context.Background()
		_, _ = pool.Exec(bg, `DELETE FROM users WHERE id = $1`, userID)
		_, _ = pool.Exec(bg, `DELETE FROM episodes WHERE series_id LIKE $1`, prefix+"%")
		_, _ = pool.Exec(bg, `DELETE FROM media_items WHERE content_id LIKE $1`, prefix+"%")
	})

	const profileID = "p1"
	const bulkCount = supersededProgressMaxRows + 100 // 2,600 > 2,500 cap
	seriesSuperseded := prefix + "series-superseded"
	seriesActive := prefix + "series-active"
	seriesBulk := prefix + "series-bulk"
	movieID := prefix + "movie"
	supersededEp1 := prefix + "sup-s1e1"
	supersededEp2 := prefix + "sup-s1e2"
	activeEp1 := prefix + "act-s1e1"
	activeEp2 := prefix + "act-s1e2"

	if _, err := pool.Exec(ctx, `INSERT INTO user_profiles (id, user_id, name) VALUES ($1, $2, 'Heavy')`, profileID, userID); err != nil {
		t.Fatalf("seed profile: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO media_items (content_id, type, title, status) VALUES
			($1, 'series', 'Superseded Series', 'matched'),
			($2, 'series', 'Active Series', 'matched'),
			($3, 'series', 'Bulk Series', 'matched'),
			($4, 'movie', 'Unfinished Movie', 'matched')
	`, seriesSuperseded, seriesActive, seriesBulk, movieID); err != nil {
		t.Fatalf("seed media items: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO episodes (content_id, series_id, season_number, episode_number, title) VALUES
			($1, $5, 1, 1, 'One'),
			($2, $5, 1, 2, 'Two'),
			($3, $6, 1, 1, 'One'),
			($4, $6, 1, 2, 'Two')
	`, supersededEp1, supersededEp2, activeEp1, activeEp2, seriesSuperseded, seriesActive); err != nil {
		t.Fatalf("seed episodes: %v", err)
	}

	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if _, err := pool.Exec(ctx, `
		INSERT INTO episodes (content_id, series_id, season_number, episode_number, title)
		SELECT $1 || 'bulk-e' || n, $2, 1, n, 'Bulk ' || n
		FROM generate_series(1, $3) AS n
	`, prefix, seriesBulk, bulkCount); err != nil {
		t.Fatalf("seed bulk episodes: %v", err)
	}

	// Seed the superseding completion at base+1m and 2,600 newer completed rows
	// starting at base+2m so the superseding completion sits past the fallback
	// path's 2,500-row scan cap.
	if _, err := pool.Exec(ctx, `
		INSERT INTO user_watch_progress (user_id, profile_id, media_item_id, position_seconds, duration_seconds, completed, updated_at) VALUES
			($1, $2, $3, 300, 1800, FALSE, $7),
			($1, $2, $4, 0, 1800, TRUE, $8),
			($1, $2, $5, 400, 1800, FALSE, $9),
			($1, $2, $6, 500, 5400, FALSE, $10)
	`, userID, profileID, supersededEp1, supersededEp2, activeEp1, movieID,
		base, base.Add(time.Minute), base.Add(30*time.Second), base.Add(-24*time.Hour)); err != nil {
		t.Fatalf("seed target progress: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO user_watch_progress (user_id, profile_id, media_item_id, position_seconds, duration_seconds, completed, updated_at)
		SELECT $1, $2, $3 || 'bulk-e' || n, 0, 1800, TRUE, $4::timestamptz + (n + 1) * interval '1 minute'
		FROM generate_series(1, $5) AS n
	`, userID, profileID, prefix, base, bulkCount); err != nil {
		t.Fatalf("seed bulk completed progress: %v", err)
	}

	sharedStore, err := pgstore.NewPostgresProvider(pool).ForUser(ctx, userID)
	if err != nil {
		t.Fatalf("open shared store: %v", err)
	}
	entries, err := sharedStore.ListProgress(ctx, profileID, "in_progress", 100, 0)
	if err != nil {
		t.Fatalf("list in-progress entries: %v", err)
	}

	filter := NewContinueWatchingProgressFilter(pool)
	want := map[string]struct{}{supersededEp1: {}}

	for _, tc := range []struct {
		name  string
		store ProgressLister
	}{
		{name: "direct PostgresUserStore", store: sharedStore},
		{name: "forwarding wrapper", store: forwardingRelationStore{inner: sharedStore}},
	} {
		cache := NewCompletedProgressCache()
		recorder.reset()
		got, err := filter.SupersededEpisodeProgressIDsCached(ctx, tc.store, userID, profileID, entries, cache)
		if err != nil {
			t.Fatalf("%s: SupersededEpisodeProgressIDsCached: %v", tc.name, err)
		}
		if !maps.Equal(got, want) {
			t.Fatalf("%s: superseded = %v, want %v", tc.name, got, want)
		}
		sqls := recorder.snapshot()
		if len(sqls) != 1 {
			t.Fatalf("%s: executed %d queries, want 1 scoped query; queries=%v", tc.name, len(sqls), sqls)
		}
		if !strings.Contains(sqls[0], "WHERE EXISTS") || strings.Contains(sqls[0], "ORDER BY updated_at DESC") {
			t.Fatalf("%s: unexpected SQL shape: %s", tc.name, sqls[0])
		}
		if len(cache.snaps) != 0 {
			t.Fatalf("%s: shared-pool path populated completed cache with %d rows", tc.name, len(cache.snaps))
		}
	}

	// Prove the fixture genuinely exercises the old 2,500-row cap: a separate
	// pool cannot share CatalogProgressRelation, so it takes the capped
	// fallback path and misses the superseding completion ranked #2,601.
	separateStore, err := pgstore.NewPostgresProvider(separatePool).ForUser(ctx, userID)
	if err != nil {
		t.Fatalf("open separate store: %v", err)
	}
	fallbackGot, err := filter.SupersededEpisodeProgressIDs(ctx, separateStore, userID, profileID, entries)
	if err != nil {
		t.Fatalf("separate-pool fallback: %v", err)
	}
	if _, missed := fallbackGot[supersededEp1]; missed {
		t.Fatalf("separate-pool fallback unexpectedly found %s past %d-row cap", supersededEp1, supersededProgressMaxRows)
	}
}

// TestSupersededEpisodeProgressPostgresFallbackParityDB verifies exact parity
// between the shared-pool PostgreSQL join path and both fallback paths
// (ListCompletedProgressSince and offset-paged ListProgress) across rewatches,
// hidden history, whole-second timestamp boundaries, later-episode ordering,
// season-0 specials separation, and profile/user isolation.
func TestSupersededEpisodeProgressPostgresFallbackParityDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()

	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect test database: %v", err)
	}
	t.Cleanup(pool.Close)

	separatePool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect separate test database pool: %v", err)
	}
	t.Cleanup(separatePool.Close)

	prefix := "cwpar-" + uuid.NewString()[:8] + "-"
	var user1, user2 int
	if err := pool.QueryRow(ctx, `
		INSERT INTO users (username, email, password_hash, role, enabled)
		VALUES ($1, $2, '', 'user', TRUE) RETURNING id
	`, prefix+"u1", prefix+"u1@example.invalid").Scan(&user1); err != nil {
		t.Fatalf("seed user1: %v", err)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO users (username, email, password_hash, role, enabled)
		VALUES ($1, $2, '', 'user', TRUE) RETURNING id
	`, prefix+"u2", prefix+"u2@example.invalid").Scan(&user2); err != nil {
		t.Fatalf("seed user2: %v", err)
	}
	t.Cleanup(func() {
		bg := context.Background()
		_, _ = pool.Exec(bg, `DELETE FROM users WHERE id = ANY($1)`, []int{user1, user2})
		_, _ = pool.Exec(bg, `DELETE FROM episodes WHERE series_id LIKE $1`, prefix+"%")
		_, _ = pool.Exec(bg, `DELETE FROM media_items WHERE content_id LIKE $1`, prefix+"%")
	})

	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("exec %q: %v", sql, err)
		}
	}

	exec(`INSERT INTO user_profiles (id, user_id, name) VALUES ('p1', $1, 'P1'), ('p2', $1, 'P2'), ('p1', $2, 'U2P1')`, user1, user2)

	addSeries := func(name string, eps [][2]int) map[string]string {
		seriesID := prefix + "series-" + name
		exec(`INSERT INTO media_items (content_id, type, title, status) VALUES ($1, 'series', $2, 'matched')`, seriesID, name)
		out := make(map[string]string, len(eps))
		for _, se := range eps {
			key := fmt.Sprintf("s%de%d", se[0], se[1])
			epID := prefix + name + "-" + key
			exec(`INSERT INTO episodes (content_id, series_id, season_number, episode_number, title) VALUES ($1, $2, $3, $4, $5)`,
				epID, seriesID, se[0], se[1], key)
			out[key] = epID
		}
		return out
	}
	seedProgress := func(uid int, pid, itemID string, pos float64, completed bool, at time.Time) {
		exec(`INSERT INTO user_watch_progress (user_id, profile_id, media_item_id, position_seconds, duration_seconds, completed, updated_at)
			VALUES ($1, $2, $3, $4, 1800, $5, $6)`, uid, pid, itemID, pos, completed, at.UTC())
	}
	hideItem := func(uid int, pid, itemID string, before time.Time) {
		exec(`INSERT INTO user_history_hidden_items (user_id, profile_id, media_item_id, hidden_before)
			VALUES ($1, $2, $3, $4)`, uid, pid, itemID, before.UTC())
	}

	base := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	wantSuperseded := make(map[string]struct{})

	// 1. Later episode in the same season supersedes.
	sSame := addSeries("same", [][2]int{{1, 1}, {1, 2}})
	seedProgress(user1, "p1", sSame["s1e1"], 300, false, base)
	seedProgress(user1, "p1", sSame["s1e2"], 0, true, base.Add(10*time.Second))
	wantSuperseded[sSame["s1e1"]] = struct{}{}

	// 2. Later episode in the next season supersedes.
	sNextSeason := addSeries("next-season", [][2]int{{1, 10}, {2, 1}})
	seedProgress(user1, "p1", sNextSeason["s1e10"], 300, false, base)
	seedProgress(user1, "p1", sNextSeason["s2e1"], 0, true, base.Add(10*time.Second))
	wantSuperseded[sNextSeason["s1e10"]] = struct{}{}

	// 3. Earlier episode (same season or previous season) completed later never supersedes.
	sEarlierSame := addSeries("earlier-same", [][2]int{{1, 2}, {1, 3}})
	seedProgress(user1, "p1", sEarlierSame["s1e3"], 300, false, base)
	seedProgress(user1, "p1", sEarlierSame["s1e2"], 0, true, base.Add(10*time.Second))
	sEarlierPrev := addSeries("earlier-prev", [][2]int{{1, 10}, {2, 1}})
	seedProgress(user1, "p1", sEarlierPrev["s2e1"], 300, false, base)
	seedProgress(user1, "p1", sEarlierPrev["s1e10"], 0, true, base.Add(10*time.Second))

	// 4. Rewatch in progress (completed=TRUE, pos>0) when later episode was completed earlier -> kept.
	sRewatchKeep := addSeries("rewatch-keep", [][2]int{{1, 1}, {1, 2}})
	seedProgress(user1, "p1", sRewatchKeep["s1e1"], 300, true, base.Add(20*time.Second))
	seedProgress(user1, "p1", sRewatchKeep["s1e2"], 0, true, base)

	// 5. Rewatch in progress (completed=TRUE, pos>0) when later episode is ALSO a newer rewatch -> earlier superseded, later kept.
	sRewatchBoth := addSeries("rewatch-both", [][2]int{{1, 1}, {1, 2}})
	seedProgress(user1, "p1", sRewatchBoth["s1e1"], 300, true, base)
	seedProgress(user1, "p1", sRewatchBoth["s1e2"], 200, true, base.Add(10*time.Second))
	wantSuperseded[sRewatchBoth["s1e1"]] = struct{}{}

	// 6. Rewatch in progress when later episode completed cleanly afterward -> superseded.
	sRewatchDone := addSeries("rewatch-done", [][2]int{{1, 1}, {1, 2}})
	seedProgress(user1, "p1", sRewatchDone["s1e1"], 300, true, base)
	seedProgress(user1, "p1", sRewatchDone["s1e2"], 0, true, base.Add(10*time.Second))
	wantSuperseded[sRewatchDone["s1e1"]] = struct{}{}

	// 7. First-watch partial on a later episode (completed=FALSE) never supersedes.
	sPartialLater := addSeries("partial-later", [][2]int{{1, 1}, {1, 2}})
	seedProgress(user1, "p1", sPartialLater["s1e1"], 300, false, base)
	seedProgress(user1, "p1", sPartialLater["s1e2"], 200, false, base.Add(10*time.Second))

	// 8. Hidden later completion at exact hidden_before = updated_at boundary does NOT supersede.
	sHiddenEq := addSeries("hidden-eq", [][2]int{{1, 1}, {1, 2}})
	seedProgress(user1, "p1", sHiddenEq["s1e1"], 300, false, base)
	seedProgress(user1, "p1", sHiddenEq["s1e2"], 0, true, base.Add(10*time.Second))
	hideItem(user1, "p1", sHiddenEq["s1e2"], base.Add(10*time.Second))

	// 9. Re-completed after hidden_before (updated_at > hidden_before) DOES supersede.
	sHiddenBefore := addSeries("hidden-before", [][2]int{{1, 1}, {1, 2}})
	seedProgress(user1, "p1", sHiddenBefore["s1e1"], 300, false, base)
	seedProgress(user1, "p1", sHiddenBefore["s1e2"], 0, true, base.Add(10*time.Second))
	hideItem(user1, "p1", sHiddenBefore["s1e2"], base.Add(9*time.Second))
	wantSuperseded[sHiddenBefore["s1e1"]] = struct{}{}

	// 10. Completions by another profile or another user never supersede.
	sIsolation := addSeries("isolation", [][2]int{{1, 1}, {1, 2}})
	seedProgress(user1, "p1", sIsolation["s1e1"], 300, false, base)
	seedProgress(user1, "p2", sIsolation["s1e2"], 0, true, base.Add(10*time.Second))
	seedProgress(user2, "p1", sIsolation["s1e2"], 0, true, base.Add(10*time.Second))

	// 11. Same whole second (+800ms) must NOT supersede (whole-second granularity).
	sSubsecSame := addSeries("subsec-same", [][2]int{{1, 1}, {1, 2}})
	seedProgress(user1, "p1", sSubsecSame["s1e1"], 300, false, base.Add(100*time.Millisecond))
	seedProgress(user1, "p1", sSubsecSame["s1e2"], 0, true, base.Add(900*time.Millisecond))

	// 12. Crossing into the next whole second (+100ms across boundary) DOES supersede.
	sSubsecNext := addSeries("subsec-next", [][2]int{{1, 1}, {1, 2}})
	seedProgress(user1, "p1", sSubsecNext["s1e1"], 300, false, base.Add(900*time.Millisecond))
	seedProgress(user1, "p1", sSubsecNext["s1e2"], 0, true, base.Add(time.Second))
	wantSuperseded[sSubsecNext["s1e1"]] = struct{}{}

	// 13. Equal whole second does NOT supersede.
	sSecEq := addSeries("sec-eq", [][2]int{{1, 1}, {1, 2}})
	seedProgress(user1, "p1", sSecEq["s1e1"], 300, false, base)
	seedProgress(user1, "p1", sSecEq["s1e2"], 0, true, base)

	// 14. 1us earlier into previous whole second does NOT supersede.
	sSubsecPrev := addSeries("subsec-prev", [][2]int{{1, 1}, {1, 2}})
	seedProgress(user1, "p1", sSubsecPrev["s1e1"], 300, false, base.Add(time.Second))
	seedProgress(user1, "p1", sSubsecPrev["s1e2"], 0, true, base.Add(time.Second-time.Microsecond))

	// 15. Special (season 0) in progress is NOT superseded by a regular episode.
	sSpecReg := addSeries("spec-reg", [][2]int{{0, 1}, {1, 1}})
	seedProgress(user1, "p1", sSpecReg["s0e1"], 300, false, base)
	seedProgress(user1, "p1", sSpecReg["s1e1"], 0, true, base.Add(10*time.Second))

	// 16. Special (season 0) IS superseded by a later special.
	sSpecLater := addSeries("spec-later", [][2]int{{0, 1}, {0, 2}})
	seedProgress(user1, "p1", sSpecLater["s0e1"], 300, false, base)
	seedProgress(user1, "p1", sSpecLater["s0e2"], 0, true, base.Add(10*time.Second))
	wantSuperseded[sSpecLater["s0e1"]] = struct{}{}

	// 17. Special is NOT superseded by an earlier special completed later.
	sSpecEarlier := addSeries("spec-earlier", [][2]int{{0, 1}, {0, 2}})
	seedProgress(user1, "p1", sSpecEarlier["s0e2"], 300, false, base)
	seedProgress(user1, "p1", sSpecEarlier["s0e1"], 0, true, base.Add(10*time.Second))

	// 18. Regular episode is NOT superseded by a special with a higher episode number.
	sRegSpec := addSeries("reg-spec", [][2]int{{0, 99}, {1, 1}})
	seedProgress(user1, "p1", sRegSpec["s1e1"], 300, false, base)
	seedProgress(user1, "p1", sRegSpec["s0e99"], 0, true, base.Add(10*time.Second))

	// 19. Movie in progress is never superseded.
	movieID := prefix + "movie"
	exec(`INSERT INTO media_items (content_id, type, title, status) VALUES ($1, 'movie', 'Movie', 'matched')`, movieID)
	seedProgress(user1, "p1", movieID, 600, false, base)

	sharedStore, err := pgstore.NewPostgresProvider(pool).ForUser(ctx, user1)
	if err != nil {
		t.Fatalf("open shared store: %v", err)
	}
	separateStore, err := pgstore.NewPostgresProvider(separatePool).ForUser(ctx, user1)
	if err != nil {
		t.Fatalf("open separate store: %v", err)
	}
	listOnlyStore := listOnlyProgressStore{inner: sharedStore}

	entries, err := sharedStore.ListProgress(ctx, "p1", "in_progress", 200, 0)
	if err != nil {
		t.Fatalf("list in-progress entries: %v", err)
	}

	filter := NewContinueWatchingProgressFilter(pool)
	checkAllPaths := func(label string, input []userstore.WatchProgress, want map[string]struct{}) {
		t.Helper()
		pgGot, err := filter.SupersededEpisodeProgressIDs(ctx, sharedStore, user1, "p1", input)
		if err != nil {
			t.Fatalf("%s postgres join: %v", label, err)
		}
		sinceGot, err := filter.SupersededEpisodeProgressIDs(ctx, separateStore, user1, "p1", input)
		if err != nil {
			t.Fatalf("%s separate-pool since fallback: %v", label, err)
		}
		pagedGot, err := filter.SupersededEpisodeProgressIDs(ctx, listOnlyStore, user1, "p1", input)
		if err != nil {
			t.Fatalf("%s offset-paged fallback: %v", label, err)
		}
		if !maps.Equal(pgGot, want) {
			t.Fatalf("%s postgres join = %v, want %v", label, pgGot, want)
		}
		if !maps.Equal(sinceGot, want) {
			t.Fatalf("%s separate-pool fallback = %v, want %v", label, sinceGot, want)
		}
		if !maps.Equal(pagedGot, want) {
			t.Fatalf("%s paged fallback = %v, want %v", label, pagedGot, want)
		}
	}

	checkAllPaths("listed in-progress entries", entries, wantSuperseded)

	// Also verify parity when a caller supplies RFC3339Nano timestamps directly
	// on entries (sub-second timestamps in the same second vs next second).
	syntheticSubsec := []userstore.WatchProgress{
		{MediaItemID: sSubsecSame["s1e1"], UpdatedAt: base.Add(500 * time.Millisecond).Format(time.RFC3339Nano)},
		{MediaItemID: sSubsecNext["s1e1"], UpdatedAt: base.Add(500 * time.Millisecond).Format(time.RFC3339Nano)},
	}
	checkAllPaths("RFC3339Nano caller entries", syntheticSubsec, map[string]struct{}{
		sSubsecNext["s1e1"]: {},
	})
}
