package jellycompat

import (
	"context"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/notifications"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

// TestResumeFilterSupersededUsesPostgresJoinAndFallbackDB pins that
// directUserDataService.FilterResumeProgress passes StreamAppUserID through to
// the shared-pool PostgreSQL superseded-episode join (resolving past the
// 2,500-row fallback cap).
func TestResumeFilterSupersededUsesPostgresJoinAndFallbackDB(t *testing.T) {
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

	prefix := "jcresume-sup-" + uuid.NewString()[:8] + "-"
	var userID int
	if err := pool.QueryRow(ctx, `
		INSERT INTO users (username, email, password_hash, role, enabled)
		VALUES ($1, $2, '', 'user', true) RETURNING id
	`, prefix+"user", prefix+"user@example.invalid").Scan(&userID); err != nil {
		t.Fatalf("seed user: %v", err)
	}
	t.Cleanup(func() {
		bg := context.Background()
		_, _ = pool.Exec(bg, `DELETE FROM users WHERE id = $1`, userID)
		_, _ = pool.Exec(bg, `DELETE FROM episodes WHERE series_id LIKE $1`, prefix+"%")
		_, _ = pool.Exec(bg, `DELETE FROM media_items WHERE content_id LIKE $1`, prefix+"%")
	})
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("exec %q: %v", sql, err)
		}
	}

	exec(`INSERT INTO user_profiles (id, user_id, name) VALUES ('p1', $1, 'Heavy')`, userID)

	seedSeries := func(name string) (string, string) {
		seriesID := prefix + "series-" + name
		e1 := prefix + name + "-e1"
		e2 := prefix + name + "-e2"
		exec(`INSERT INTO media_items (content_id, type, title, status) VALUES ($1, 'series', $2, 'matched')`, seriesID, name)
		exec(`INSERT INTO episodes (content_id, series_id, season_number, episode_number, title) VALUES ($1, $3, 1, 1, 'One'), ($2, $3, 1, 2, 'Two')`, e1, e2, seriesID)
		return e1, e2
	}

	supE1, supE2 := seedSeries("superseded")
	actE1, _ := seedSeries("active")

	const bulkCount = 2600
	bulkSeries := prefix + "series-bulk"
	exec(`INSERT INTO media_items (content_id, type, title, status) VALUES ($1, 'series', 'Bulk', 'matched')`, bulkSeries)
	exec(`INSERT INTO episodes (content_id, series_id, season_number, episode_number, title)
		SELECT $1 || 'bulk-e' || n, $2, 1, n, 'Bulk ' || n FROM generate_series(1, $3) AS n`, prefix, bulkSeries, bulkCount)

	base := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	exec(`INSERT INTO user_watch_progress (user_id, profile_id, media_item_id, position_seconds, duration_seconds, completed, updated_at) VALUES
		($1, 'p1', $2, 300, 1800, FALSE, $5),
		($1, 'p1', $3, 0, 1800, TRUE, $6),
		($1, 'p1', $4, 400, 1800, FALSE, $7)
	`, userID, supE1, supE2, actE1,
		base, base.Add(time.Minute), base.Add(30*time.Second))
	exec(`INSERT INTO user_watch_progress (user_id, profile_id, media_item_id, position_seconds, duration_seconds, completed, updated_at)
		SELECT $1, 'p1', $2 || 'bulk-e' || n, 0, 1800, TRUE, $3::timestamptz + (n + 2) * interval '1 minute'
		FROM generate_series(1, $4) AS n`, userID, prefix, base, bulkCount)

	// Shared-pool production wiring (notifications-wrapped PostgresProvider).
	sharedProvider := notifications.WrapUserStoreProvider(pgstore.NewPostgresProvider(pool), &notifications.System{})
	sharedSvc := newDirectUserDataService(sharedProvider, nil, nil, nil, nil, catalog.NewContinueWatchingProgressFilter(pool), nil, nil)
	session := &Session{StreamAppUserID: userID, ProfileID: "p1"}

	entries, err := sharedSvc.ListProgress(ctx, session, "in_progress", 100, 0)
	if err != nil {
		t.Fatalf("ListProgress: %v", err)
	}
	filtered, err := sharedSvc.FilterResumeProgress(ctx, session, entries)
	if err != nil {
		t.Fatalf("FilterResumeProgress: %v", err)
	}
	ids := make([]string, 0, len(filtered))
	for _, e := range filtered {
		ids = append(ids, e.MediaItemID)
	}
	want := []string{actE1}
	if !slices.Equal(ids, want) {
		t.Fatalf("FilterResumeProgress = %v, want %v", ids, want)
	}
}
