package handlers

import (
	"context"
	"fmt"
	"os"
	"reflect"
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
		"users", "media_folders", "media_items", "episodes", "media_item_libraries",
		"media_files", "stream_nodes", "admin_playback_history", "playback_sessions_sync", "user_profiles",
		"playback_plan_outcomes", "playback_start_refusals",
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

func TestResolveInsightsWindowLegacyTimezoneAlias(t *testing.T) {
	now := time.Date(2026, 12, 28, 2, 35, 51, 0, time.UTC)
	calcutta, err := resolveInsightsWindow(now, InsightsRange30d, "", "", "Asia/Calcutta")
	if err != nil {
		t.Fatalf("resolveInsightsWindow(Asia/Calcutta): %v", err)
	}
	kolkata, err := resolveInsightsWindow(now, InsightsRange30d, "", "", "Asia/Kolkata")
	if err != nil {
		t.Fatalf("resolveInsightsWindow(Asia/Kolkata): %v", err)
	}
	if calcutta.TZ != "Asia/Calcutta" {
		t.Fatalf("calcutta.TZ = %q, want %q", calcutta.TZ, "Asia/Calcutta")
	}
	if !calcutta.From.Equal(kolkata.From) || !calcutta.To.Equal(kolkata.To) ||
		calcutta.FromLocalDate != kolkata.FromLocalDate || calcutta.ToLocalDate != kolkata.ToLocalDate {
		t.Fatalf("window mismatch: calcutta=%+v kolkata=%+v", calcutta, kolkata)
	}
}

type insightsTimezoneSeed struct {
	dayStr string
	asOf   time.Time
}

func seedInsightsTimezoneData(t *testing.T, pool *pgxpool.Pool) insightsTimezoneSeed {
	t.Helper()
	ctx := t.Context()

	var userID, libID, fileID int
	if err := pool.QueryRow(ctx, `INSERT INTO users (username, role) VALUES ('ist-viewer', 'user') RETURNING id`).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name) VALUES ('movies', 'Movies') RETURNING id`).Scan(&libID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO media_items (content_id, type, title, year) VALUES ('M-IST', 'movie', 'Monsoon', 2024)`); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO media_files (media_folder_id, file_path, content_id, resolution) VALUES ($1, '/movies/monsoon.mkv', 'M-IST', '1080p') RETURNING id`, libID).Scan(&fileID); err != nil {
		t.Fatal(err)
	}

	// 19:00 UTC on (day - 1) is 00:30 IST (+05:30) on day, crossing the UTC
	// midnight boundary so both Asia/Calcutta and Asia/Kolkata bucket it on day.
	day := time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -2)
	dayStr := day.Format("2006-01-02")
	playStart := day.Add(-5 * time.Hour)         // 00:30 IST on day
	failStart := playStart.Add(15 * time.Minute) // 00:45 IST on day
	refusedAt := playStart.Add(20 * time.Minute) // 00:50 IST on day
	asOf := time.Now().UTC().Add(time.Minute)

	if _, err := pool.Exec(ctx, `
		INSERT INTO admin_playback_history
			(session_id, user_id, profile_id, media_item_id, media_file_id, play_method, client_name, device_platform,
			 started_at, ended_at, watched_seconds, played_seconds, measured, completed, end_reason)
		VALUES
			('tz-play-1', $1, 'default', 'M-IST', $2, 'direct', 'Silo Web', 'web', $3, $4, 1800, 1800, TRUE, TRUE, 'stopped'),
			('tz-fail-1', $1, 'default', 'M-IST', $2, 'transcode', 'Silo Web', 'web', $5, $6, 0, 0, TRUE, FALSE, 'aborted')`,
		userID, fileID, playStart, playStart.Add(30*time.Minute), failStart, failStart.Add(5*time.Second),
	); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO playback_plan_outcomes
			(session_id, plan_id, user_id, play_method, failed, failure_classification, created_at)
		VALUES
			('tz-fail-1', 'plan-1', $1, 'transcode', TRUE, 'transcode_error', $2)`,
		userID, failStart,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO playback_start_refusals
			(user_id, profile_id, media_item_id, media_file_id, reason, client_name, device_platform, refused_at)
		VALUES
			($1, 'default', 'M-IST', $2, 'source_unreadable', 'Silo Web', 'web', $3)`,
		userID, fileID, refusedAt,
	); err != nil {
		t.Fatal(err)
	}
	return insightsTimezoneSeed{dayStr: dayStr, asOf: asOf}
}

func assertInsightsActivityInTZ(t *testing.T, h *AdminHandler, seed insightsTimezoneSeed, tz string) *AdminInsightsActivity {
	t.Helper()
	res, err := h.ReadAdminInsightsActivity(t.Context(), AdminInsightsWindowQuery{
		Range:    InsightsRangeCustom,
		FromDate: seed.dayStr,
		ToDate:   seed.dayStr,
		TZ:       tz,
	}, false)
	if err != nil {
		t.Fatalf("ReadAdminInsightsActivity(%q): %v", tz, err)
	}
	if res.TZ != tz {
		t.Fatalf("TZ = %q, want %q", res.TZ, tz)
	}
	if res.Summary.Plays != 1 || res.Summary.Sessions != 2 {
		t.Fatalf("summary plays/sessions = %d/%d, want 1/2", res.Summary.Plays, res.Summary.Sessions)
	}
	if len(res.Buckets) != 1 || res.Buckets[0].LabelDate != seed.dayStr {
		t.Fatalf("buckets = %+v, want single bucket on %s", res.Buckets, seed.dayStr)
	}
	if len(res.Heatmap) != 1 || res.Heatmap[0].Hour != 0 || res.Heatmap[0].Plays != 1 {
		t.Fatalf("heatmap = %+v, want single cell at hour 0 with 1 play", res.Heatmap)
	}
	return res
}

func assertInsightsProblemsInTZ(t *testing.T, h *AdminHandler, seed insightsTimezoneSeed, groupBy string, legacy bool, tz string) *AdminInsightsProblems {
	t.Helper()
	res, err := h.ReadAdminInsightsProblems(t.Context(), AdminInsightsProblemsQuery{
		AdminInsightsWindowQuery: AdminInsightsWindowQuery{
			Range:    InsightsRangeCustom,
			FromDate: seed.dayStr,
			ToDate:   seed.dayStr,
			TZ:       tz,
		},
		Legacy:        legacy,
		AsOf:          seed.asOf,
		GroupBy:       groupBy,
		GroupsLimit:   10,
		ProblemsLimit: 10,
		RefusalsLimit: 10,
	}, false)
	if err != nil {
		t.Fatalf("ReadAdminInsightsProblems(%q): %v", tz, err)
	}
	if res.TZ != tz {
		t.Fatalf("TZ = %q, want %q", res.TZ, tz)
	}
	if res.Totals.FailedStarts != 1 || res.Totals.RefusedStarts.Fault != 1 {
		t.Fatalf("totals = %+v, want 1 failed start and 1 fault refusal", res.Totals)
	}
	if !legacy {
		wantTimeline := []AdminInsightsProblemsDay{{
			Date:         seed.dayStr,
			FailedStarts: 1,
			Fault:        1,
		}}
		if !reflect.DeepEqual(res.Timeline, wantTimeline) {
			t.Fatalf("timeline = %+v, want %+v", res.Timeline, wantTimeline)
		}
	}
	return res
}

func assertInsightsAliasParity(t *testing.T, h *AdminHandler, seed insightsTimezoneSeed) {
	t.Helper()
	t.Run("activity", func(t *testing.T) {
		calcutta := assertInsightsActivityInTZ(t, h, seed, "Asia/Calcutta")
		kolkata := assertInsightsActivityInTZ(t, h, seed, "Asia/Kolkata")
		if !calcutta.From.Equal(kolkata.From) || !calcutta.To.Equal(kolkata.To) {
			t.Fatalf("window mismatch: calcutta=[%v,%v) kolkata=[%v,%v)", calcutta.From, calcutta.To, kolkata.From, kolkata.To)
		}
		if calcutta.Summary != kolkata.Summary {
			t.Fatalf("summary mismatch: calcutta=%+v kolkata=%+v", calcutta.Summary, kolkata.Summary)
		}
		if !reflect.DeepEqual(calcutta.Buckets, kolkata.Buckets) {
			t.Fatalf("buckets mismatch:\ncalcutta=%+v\nkolkata =%+v", calcutta.Buckets, kolkata.Buckets)
		}
		if !reflect.DeepEqual(calcutta.Heatmap, kolkata.Heatmap) {
			t.Fatalf("heatmap mismatch:\ncalcutta=%+v\nkolkata =%+v", calcutta.Heatmap, kolkata.Heatmap)
		}
	})

	t.Run("problems", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			groupBy string
			legacy  bool
		}{
			{name: "page_client", groupBy: InsightsProblemsGroupClient, legacy: false},
			{name: "page_play_method", groupBy: InsightsProblemsGroupPlayMethod, legacy: false},
			{name: "legacy_client", groupBy: InsightsProblemsGroupClient, legacy: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				calcutta := assertInsightsProblemsInTZ(t, h, seed, tc.groupBy, tc.legacy, "Asia/Calcutta")
				kolkata := assertInsightsProblemsInTZ(t, h, seed, tc.groupBy, tc.legacy, "Asia/Kolkata")
				if !calcutta.From.Equal(kolkata.From) || !calcutta.To.Equal(kolkata.To) {
					t.Fatalf("window mismatch: calcutta=[%v,%v) kolkata=[%v,%v)", calcutta.From, calcutta.To, kolkata.From, kolkata.To)
				}
				if calcutta.Totals != kolkata.Totals {
					t.Fatalf("totals mismatch: calcutta=%+v kolkata=%+v", calcutta.Totals, kolkata.Totals)
				}
				if !reflect.DeepEqual(calcutta.Timeline, kolkata.Timeline) {
					t.Fatalf("timeline mismatch:\ncalcutta=%+v\nkolkata =%+v", calcutta.Timeline, kolkata.Timeline)
				}
				if !reflect.DeepEqual(calcutta.Groups, kolkata.Groups) {
					t.Fatalf("groups mismatch:\ncalcutta=%+v\nkolkata =%+v", calcutta.Groups, kolkata.Groups)
				}
				if !reflect.DeepEqual(calcutta.Problems, kolkata.Problems) {
					t.Fatalf("problems mismatch:\ncalcutta=%+v\nkolkata =%+v", calcutta.Problems, kolkata.Problems)
				}
				if !reflect.DeepEqual(calcutta.Refusals, kolkata.Refusals) {
					t.Fatalf("refusals mismatch:\ncalcutta=%+v\nkolkata =%+v", calcutta.Refusals, kolkata.Refusals)
				}
			})
		}
	})
}

// TestAdminInsightsTimezoneBucketingDB is the portable DB contract: it verifies
// IST (+05:30) UTC-midnight-crossing bucketing in both Insights Activity and
// Insights Problems on every PostgreSQL host (including hosts without
// tzdata-legacy), and also verifies Asia/Calcutta parity when PostgreSQL carries
// legacy timezone aliases.
func TestAdminInsightsTimezoneBucketingDB(t *testing.T) {
	pool := insightsTestPool(t)
	seed := seedInsightsTimezoneData(t, pool)
	h := &AdminHandler{pool: pool}

	t.Run("activity_kolkata", func(t *testing.T) {
		assertInsightsActivityInTZ(t, h, seed, "Asia/Kolkata")
	})
	t.Run("problems_kolkata", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			groupBy string
			legacy  bool
		}{
			{name: "page_client", groupBy: InsightsProblemsGroupClient, legacy: false},
			{name: "page_play_method", groupBy: InsightsProblemsGroupPlayMethod, legacy: false},
			{name: "legacy_client", groupBy: InsightsProblemsGroupClient, legacy: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				assertInsightsProblemsInTZ(t, h, seed, tc.groupBy, tc.legacy, "Asia/Kolkata")
			})
		}
	})

	var hasLegacyAlias bool
	if err := pool.QueryRow(t.Context(), `SELECT EXISTS (SELECT 1 FROM pg_timezone_names WHERE name = 'Asia/Calcutta')`).Scan(&hasLegacyAlias); err != nil {
		t.Fatal(err)
	}
	if hasLegacyAlias {
		t.Run("legacy_alias_parity", func(t *testing.T) {
			assertInsightsAliasParity(t, h, seed)
		})
	}
}

// TestAdminInsightsLegacyTimezoneAliasDB verifies Asia/Calcutta vs Asia/Kolkata
// parity in both Insights paths. Set SILO_REQUIRE_LEGACY_TZDATA=1 (such as when
// validating the omnibus image's bundled PostgreSQL) to fail instead of skipping
// if the database host lacks tzdata-legacy.
func TestAdminInsightsLegacyTimezoneAliasDB(t *testing.T) {
	pool := insightsTestPool(t)
	if os.Getenv("SILO_REQUIRE_LEGACY_TZDATA") != "1" {
		var hasLegacyAlias bool
		if err := pool.QueryRow(t.Context(), `SELECT EXISTS (SELECT 1 FROM pg_timezone_names WHERE name = 'Asia/Calcutta')`).Scan(&hasLegacyAlias); err != nil {
			t.Fatal(err)
		}
		if !hasLegacyAlias {
			t.Skip("PostgreSQL host lacks legacy timezone alias Asia/Calcutta (tzdata-legacy not installed)")
		}
	}
	seed := seedInsightsTimezoneData(t, pool)
	h := &AdminHandler{pool: pool}
	assertInsightsAliasParity(t, h, seed)
}
