package handlers

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func insightsTestPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	admin, err := pgxpool.New(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.Close)
	schema := pgx.Identifier{fmt.Sprintf("insights_%d", time.Now().UnixNano())}.Sanitize()
	if _, err := admin.Exec(t.Context(), "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = admin.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE")
	})
	tables := []string{
		"users", "media_folders", "media_items", "seasons", "episodes", "media_item_libraries",
		"media_files", "stream_nodes", "admin_playback_history", "playback_sessions_sync", "user_profiles",
		"dashboard_metric_samples", "dashboard_node_egress_samples",
		"dashboard_metric_daily", "dashboard_node_egress_daily", "ai_usage_daily",
	}
	for _, tbl := range tables {
		if _, err := admin.Exec(t.Context(), fmt.Sprintf("CREATE TABLE %s.%s (LIKE public.%s INCLUDING ALL)", schema, tbl, tbl)); err != nil {
			t.Fatalf("clone table %s: %v", tbl, err)
		}
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func TestResolveInsightsWindowMidnightDST(t *testing.T) {
	// America/Santiago springs forward from 00:00 (-04) directly to 01:00 (-03) on 2026-09-06.
	win, err := resolveInsightsWindow(
		time.Date(2026, 9, 10, 12, 0, 0, 0, time.UTC),
		InsightsRangeCustom, "2026-09-06", "2026-09-06", "America/Santiago",
	)
	if err != nil {
		t.Fatal(err)
	}
	wantFrom := time.Date(2026, 9, 6, 4, 0, 0, 0, time.UTC)
	wantTo := time.Date(2026, 9, 7, 3, 0, 0, 0, time.UTC)
	if !win.From.Equal(wantFrom) || !win.To.Equal(wantTo) {
		t.Fatalf("Santiago DST start day = [%v, %v), want [%v, %v)", win.From, win.To, wantFrom, wantTo)
	}
}
