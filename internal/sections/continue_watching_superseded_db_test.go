package sections

import (
	"context"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/notifications"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

type sectionSQLRecorder struct {
	mu   sync.Mutex
	sqls []string
}

func (r *sectionSQLRecorder) reset() {
	r.mu.Lock()
	r.sqls = nil
	r.mu.Unlock()
}

func (r *sectionSQLRecorder) snapshot() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, len(r.sqls))
	copy(out, r.sqls)
	return out
}

func (r *sectionSQLRecorder) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	r.mu.Lock()
	r.sqls = append(r.sqls, strings.Join(strings.Fields(data.SQL), " "))
	r.mu.Unlock()
	return ctx
}

func (*sectionSQLRecorder) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// TestContinueWatchingSupersededUsesPostgresJoinAndFallbackDB pins that the
// Continue Watching section fetcher threads userID through to the shared-pool
// PostgreSQL superseded-episode join (including through the production
// notifications store wrapper, resolving past the 2,500-row fallback cap with
// no completed-history scan) and still filters cleanly on the separate-pool
// fallback path.
func TestContinueWatchingSupersededUsesPostgresJoinAndFallbackDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()

	recorder := &sectionSQLRecorder{}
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
		t.Fatalf("connect separate test pool: %v", err)
	}
	t.Cleanup(separatePool.Close)

	prefix := "cwsec-sup-" + uuid.NewString()[:8] + "-"
	var libraryID, userID int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('series', $1, true) RETURNING id`, prefix+"lib").Scan(&libraryID); err != nil {
		t.Fatalf("seed library: %v", err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO users (username, email, password_hash, role, enabled) VALUES ($1, $2, '', 'user', true) RETURNING id`, prefix+"user", prefix+"user@example.invalid").Scan(&userID); err != nil {
		t.Fatalf("seed user: %v", err)
	}
	t.Cleanup(func() {
		bg := context.Background()
		_, _ = pool.Exec(bg, `DELETE FROM users WHERE id = $1`, userID)
		_, _ = pool.Exec(bg, `DELETE FROM media_files WHERE media_folder_id = $1`, libraryID)
		_, _ = pool.Exec(bg, `DELETE FROM episodes WHERE series_id LIKE $1`, prefix+"%")
		_, _ = pool.Exec(bg, `DELETE FROM media_items WHERE content_id LIKE $1`, prefix+"%")
		_, _ = pool.Exec(bg, `DELETE FROM media_folders WHERE id = $1`, libraryID)
	})
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("exec %q: %v", sql, err)
		}
	}

	exec(`INSERT INTO user_profiles (id, user_id, name) VALUES ('p1', $1, 'Heavy'), ('p2', $1, 'Fallback')`, userID)

	seedShow := func(name string, episodeCount int, withFiles bool) (string, []string) {
		seriesID := prefix + "series-" + name
		exec(`INSERT INTO media_items (content_id, type, title, status) VALUES ($1, 'series', $2, 'matched')`, seriesID, name)
		exec(`INSERT INTO media_item_libraries (content_id, media_folder_id, first_seen_at) VALUES ($1, $2, now())`, seriesID, libraryID)
		eps := make([]string, episodeCount)
		for i := 1; i <= episodeCount; i++ {
			epID := prefix + name + "-e" + string(rune('0'+i))
			eps[i-1] = epID
			exec(`INSERT INTO episodes (content_id, series_id, season_number, episode_number, title, overview, runtime, rating_imdb) VALUES ($1, $2, 1, $3, 'Ep', '', 45, 0)`, epID, seriesID, i)
			if withFiles {
				exec(`INSERT INTO media_files (content_id, episode_id, media_folder_id, file_path) VALUES ($1, $2, $3, $4)`, seriesID, epID, libraryID, "/"+epID+".mkv")
				exec(`INSERT INTO episode_libraries (episode_id, media_folder_id) VALUES ($1, $2)`, epID, libraryID)
			}
		}
		return seriesID, eps
	}

	_, supEps := seedShow("superseded", 2, true)
	_, actEps := seedShow("active", 2, true)
	_, rewatchEps := seedShow("rewatch", 2, true)

	// 2,600 newer completed rows (> 2,500 fallback cap) for p1.
	const bulkCount = 2600
	bulkSeries := prefix + "series-bulk"
	exec(`INSERT INTO media_items (content_id, type, title, status) VALUES ($1, 'series', 'Bulk', 'matched')`, bulkSeries)
	exec(`INSERT INTO episodes (content_id, series_id, season_number, episode_number, title)
		SELECT $1 || 'bulk-e' || n, $2, 1, n, 'Bulk ' || n FROM generate_series(1, $3) AS n`, prefix, bulkSeries, bulkCount)

	base := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	// p1: superseded e1 (at base), superseded e2 completed at base+1m,
	// active e1 at base+30s, rewatch e1 (completed=TRUE, pos=300) at base+2m
	// with rewatch e2 completed earlier at base, plus 2,600 bulk completions
	// starting at base+3m.
	exec(`INSERT INTO user_watch_progress (user_id, profile_id, media_item_id, position_seconds, duration_seconds, completed, updated_at) VALUES
		($1, 'p1', $2, 300, 1800, FALSE, $7),
		($1, 'p1', $3, 0, 1800, TRUE, $8),
		($1, 'p1', $4, 400, 1800, FALSE, $9),
		($1, 'p1', $5, 300, 1800, TRUE, $10),
		($1, 'p1', $6, 0, 1800, TRUE, $7),
		($1, 'p2', $2, 300, 1800, FALSE, $7),
		($1, 'p2', $3, 0, 1800, TRUE, $8),
		($1, 'p2', $4, 400, 1800, FALSE, $9)
	`, userID, supEps[0], supEps[1], actEps[0], rewatchEps[0], rewatchEps[1],
		base, base.Add(time.Minute), base.Add(30*time.Second), base.Add(2*time.Minute))
	exec(`INSERT INTO user_watch_progress (user_id, profile_id, media_item_id, position_seconds, duration_seconds, completed, updated_at)
		SELECT $1, 'p1', $2 || 'bulk-e' || n, 0, 1800, TRUE, $3::timestamptz + (n + 2) * interval '1 minute'
		FROM generate_series(1, $4) AS n`, userID, prefix, base, bulkCount)

	resolved := ResolvedSection{
		ID:             "continue-watching",
		SectionType:    SectionContinueWatching,
		Title:          "Continue Watching",
		ItemLimit:      10,
		Config:         ContinueTypeConfig(ContinueTypeWatching),
		SuppressNextUp: true,
	}
	filter := catalog.AccessFilter{AllowedLibraryIDs: []int{libraryID}}

	// Shared-pool path wrapped the way production cmd/silo wraps it.
	fetcher := NewFetcher(pool)
	fetcher.StoreProvider = notifications.WrapUserStoreProvider(pgstore.NewPostgresProvider(pool), &notifications.System{})
	recorder.reset()
	got, err := fetcher.FetchOne(ctx, resolved, nil, filter.AllowedLibraryIDs, userID, "p1", filter)
	if err != nil {
		t.Fatalf("shared-pool FetchOne: %v", err)
	}
	wantShared := []string{rewatchEps[0], actEps[0]}
	if ids := contentIDs(got.Items); !slices.Equal(ids, wantShared) {
		t.Fatalf("shared-pool items = %v, want %v", ids, wantShared)
	}
	for _, sql := range recorder.snapshot() {
		if strings.Contains(sql, "AND completed = TRUE") && strings.Contains(sql, "ORDER BY updated_at DESC") {
			t.Fatalf("shared-pool path ran a completed-history scan query: %s", sql)
		}
	}

	// Separate-pool fallback path still filters superseded episodes cleanly.
	fallbackFetcher := NewFetcher(pool)
	fallbackFetcher.StoreProvider = pgstore.NewPostgresProvider(separatePool)
	fallbackGot, err := fallbackFetcher.FetchOne(ctx, resolved, nil, filter.AllowedLibraryIDs, userID, "p2", filter)
	if err != nil {
		t.Fatalf("separate-pool FetchOne: %v", err)
	}
	wantFallback := []string{actEps[0]}
	if ids := contentIDs(fallbackGot.Items); !slices.Equal(ids, wantFallback) {
		t.Fatalf("separate-pool items = %v, want %v", ids, wantFallback)
	}
}
