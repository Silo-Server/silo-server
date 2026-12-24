package metadata

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/models"
)

func episodeRefreshDebtTestPool(t *testing.T) (*pgxpool.Pool, *seasonEpisodeQueryTracer) {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	config, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	tracer := &seasonEpisodeQueryTracer{}
	config.ConnConfig.Tracer = tracer
	config.MaxConns = 1
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	// A session-local table isolates these assertions from the database's
	// catalog and avoids requiring an entire migrated Silo deployment.
	_, err = pool.Exec(ctx, `CREATE TEMP TABLE episodes (content_id TEXT PRIMARY KEY, series_id TEXT NOT NULL);
	CREATE TEMP TABLE metadata_refresh_debt (
		target_type TEXT NOT NULL, content_id TEXT NOT NULL, match_folder_id INTEGER, match_request_id UUID,
		priority INTEGER NOT NULL DEFAULT 0, reason_mask BIGINT NOT NULL DEFAULT 0,
		next_refresh_at TIMESTAMPTZ NOT NULL, claimed_at TIMESTAMPTZ,
		lease_expires_at TIMESTAMPTZ, last_attempt_at TIMESTAMPTZ, last_success_at TIMESTAMPTZ,
		attempt_count INTEGER NOT NULL DEFAULT 0, last_error TEXT NOT NULL DEFAULT '',
		updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(), PRIMARY KEY (target_type, content_id)
	)`)
	if err != nil {
		t.Fatal(err)
	}
	return pool, tracer
}

func TestRefreshSeriesEpisodeMetadataStateDebtQueries(t *testing.T) {
	pool, tracer := episodeRefreshDebtTestPool(t)
	ctx := t.Context()
	for _, count := range []int{1, 100, 1000} {
		for _, mixed := range []bool{false, true} {
			t.Run(fmt.Sprintf("episodes=%d/mixed=%t", count, mixed), func(t *testing.T) {
				if _, err := pool.Exec(ctx, `TRUNCATE metadata_refresh_debt, episodes`); err != nil {
					t.Fatal(err)
				}
				now := time.Now().UTC().Truncate(time.Microsecond)
				episodes := newFakeEpisodeRepo()
				items := newFakeItemRepo()
				items.items["series"] = &models.MediaItem{ContentID: "series"}
				for i := range count {
					id := fmt.Sprintf("episode-%d", i)
					episodes.episodes[id] = &models.Episode{ContentID: id, SeriesID: "series", Title: "Complete", TmdbID: "123"}
				}
				if _, err := pool.Exec(ctx, `INSERT INTO episodes SELECT 'episode-' || n, 'series' FROM generate_series(0, $1::int - 1) n`, count); err != nil {
					t.Fatal(err)
				}
				if mixed {
					episodes.episodes["incomplete"] = &models.Episode{ContentID: "incomplete", SeriesID: "series", Title: "TBA", TmdbID: "124", AirDate: &now}
					aired := now.Add(-36 * time.Hour)
					episodes.episodes["new"] = &models.Episode{ContentID: "new", SeriesID: "series", Title: "TBA", TmdbID: "125", AirDate: &aired}
				}
				_, err := pool.Exec(ctx, `INSERT INTO metadata_refresh_debt (target_type, content_id, next_refresh_at)
					SELECT 'episode', 'episode-' || n, NOW() FROM generate_series(0, $1::int - 1) n;
				`, count)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := pool.Exec(ctx, `INSERT INTO metadata_refresh_debt (target_type, content_id, next_refresh_at)
					VALUES ('item', 'episode-0', NOW()), ('episode', 'unrelated', NOW())`); err != nil {
					t.Fatal(err)
				}
				if mixed {
					if _, err := pool.Exec(ctx, `INSERT INTO metadata_refresh_debt (target_type, content_id, next_refresh_at, attempt_count)
						VALUES ('episode', 'incomplete', NOW(), $1)`, refreshDebtEpisodeTerminalAttempts); err != nil {
						t.Fatal(err)
					}
				}
				service := &MetadataService{itemRepo: items, episodeRepo: episodes, refreshDebtRepo: NewRefreshDebtRepository(pool)}
				tracer.reset()
				started := time.Now()
				service.refreshSeriesEpisodeMetadataState(ctx, "series", now)
				queries := tracer.count()
				t.Logf("complete=%d mixed=%t queries=%d elapsed=%s", count, mixed, queries, time.Since(started))
				wantQueries := 2
				if mixed {
					wantQueries += 2
				}
				if queries != wantQueries {
					t.Fatalf("queries = %d, want %d", queries, wantQueries)
				}
				var remaining int
				if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM metadata_refresh_debt`).Scan(&remaining); err != nil {
					t.Fatal(err)
				}
				wantRemaining := 2
				if mixed {
					wantRemaining += 2
					debt, err := service.refreshDebtRepo.GetTarget(ctx, RefreshTargetEpisode, "incomplete")
					if err != nil || debt.ReasonMask != RefreshDebtReasonEpisodeIncomplete || !debt.NextRefreshAt.Equal(now.Add(48*time.Hour)) {
						t.Fatalf("incomplete debt = %#v, error = %v", debt, err)
					}
					// A row that is not parked keeps its ordinary first wait.
					debt, err = service.refreshDebtRepo.GetTarget(ctx, RefreshTargetEpisode, "new")
					if err != nil || !debt.NextRefreshAt.Equal(now.Add(24*time.Hour)) {
						t.Fatalf("new debt = %#v, error = %v", debt, err)
					}
				}
				if remaining != wantRemaining || items.items["series"].EpisodeMetadataIncomplete != mixed {
					t.Fatalf("remaining debt = %d, want %d; series incomplete = %t", remaining, wantRemaining, items.items["series"].EpisodeMetadataIncomplete)
				}
			})
		}
	}
}

// A provider that never answers, or a server that stops, leaves the claim
// unsettled. Claiming the row again must not use up another of its attempts,
// or an outage of a day would park everything waiting for details (#5461).
func TestUnsettledRefreshClaimIsCountedOnceDB(t *testing.T) {
	pool := chainBuiltinTestPool(t)
	ctx := t.Context()
	folderID := insertTestFolder(t, pool, "movies")
	contentID := fmt.Sprintf("movie-claim-%d", time.Now().UnixNano())
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM metadata_refresh_debt WHERE content_id = $1`, contentID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = $1`, contentID)
	})
	for _, sql := range []string{
		`INSERT INTO media_items (content_id, type, title, status) VALUES ($1, 'movie', 'Claimed', 'matched')`,
		fmt.Sprintf(`INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, %d)`, folderID),
		`INSERT INTO metadata_refresh_debt (target_type, content_id, priority, reason_mask, next_refresh_at) VALUES ('item', $1, 1000, 8, NOW())`,
	} {
		if _, err := pool.Exec(ctx, sql, contentID); err != nil {
			t.Fatal(err)
		}
	}
	debts := NewRefreshDebtRepository(pool)
	claim := func(want int) {
		t.Helper()
		rows, err := debts.ClaimDue(ctx, 1)
		if err != nil || len(rows) != 1 || rows[0].ContentID != contentID || rows[0].AttemptCount != want {
			t.Fatalf("claimed %+v, error %v, want %s at attempt %d", rows, err, contentID, want)
		}
	}
	claim(1)
	if _, err := pool.Exec(ctx, `UPDATE metadata_refresh_debt SET lease_expires_at = NOW() - INTERVAL '1 minute' WHERE content_id = $1`, contentID); err != nil {
		t.Fatal(err)
	}
	claim(1)
	if err := debts.MarkSuccess(ctx, contentID, 1000, RefreshDebtReasonCoreMetadataIncomplete, time.Now()); err != nil {
		t.Fatal(err)
	}
	claim(2)
}
