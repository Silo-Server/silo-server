package usage

import (
	"context"
	"fmt"
	"os"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func usageTestPool(t *testing.T) *pgxpool.Pool {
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
	schema := pgx.Identifier{fmt.Sprintf("ai_usage_%d", time.Now().UnixNano())}.Sanitize()
	if _, err := admin.Exec(t.Context(), "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = admin.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE")
	})
	if _, err := admin.Exec(t.Context(), "CREATE TABLE "+schema+".ai_usage_daily (LIKE public.ai_usage_daily INCLUDING ALL)"); err != nil {
		t.Fatal(err)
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

func TestUsageStoreSumsRequestsIntoDailyReportDB(t *testing.T) {
	pool := usageTestPool(t)
	ctx := t.Context()
	day1 := time.Date(2026, 11, 30, 23, 59, 0, 0, time.UTC)
	day2 := time.Date(2026, 12, 1, 0, 1, 0, 0, time.UTC)
	chat := Usage{ProviderID: "openai-1", Model: "gpt-test", Feature: FeatureSubtitleTranslation, InputTokens: 100, CachedInputTokens: 40, OutputTokens: 30}
	meta := Usage{ProviderID: "openai-1", Model: "gpt-test", Feature: FeatureMetadataTranslation, InputTokens: 10, OutputTokens: 5}
	asr := Usage{ProviderID: "groq-1", Model: "whisper", Feature: FeatureTranscription, AudioSeconds: 90.5}

	// Two stores stand in for two API replicas writing the same rows at once.
	replicas := []*Store{NewStore(pool, nil), NewStore(pool, nil)}
	for _, s := range replicas {
		s.now = func() time.Time { return day1 }
	}
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Go(func() { replicas[i%2].Record(ctx, chat) })
	}
	wg.Wait()
	replicas[0].now = func() time.Time { return day2 }
	replicas[0].Record(ctx, chat)
	replicas[0].Record(ctx, meta)
	replicas[0].Record(ctx, asr)

	since, err := TrackingSince(ctx, pool)
	if err != nil || since == nil || since.Format(time.DateOnly) != "2026-11-30" {
		t.Fatalf("TrackingSince = %v, %v; want 2026-11-30", since, err)
	}

	// The migration's apply time is stored in the server's own timezone:
	// 08:00 on Jan 1 in Tokyo is still Dec 31 in UTC.
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if _, err := tx.Exec(ctx, `SET LOCAL TimeZone = 'Asia/Tokyo'`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO public.goose_db_version (version_id, is_applied, tstamp) VALUES ($1, true, '2020-01-01 08:00')`, trackingMigration); err != nil {
		t.Fatal(err)
	}
	since, err = TrackingSince(ctx, tx)
	if err != nil || since == nil || since.Format(time.DateOnly) != "2019-12-31" {
		t.Fatalf("TrackingSince in Tokyo = %v, %v; want 2019-12-31", since, err)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}

	report, err := Read(ctx, pool, "2026-12-01", "2026-12-01")
	if err != nil {
		t.Fatal(err)
	}
	wantDay := Totals{Requests: 3, InputTokens: 110, CachedInputTokens: 40, OutputTokens: 35, AudioSeconds: 90.5}
	if report.Summary != wantDay {
		t.Errorf("one-day summary = %+v, want %+v", report.Summary, wantDay)
	}

	report, err = Read(ctx, pool, "2026-11-01", "2026-12-31")
	if err != nil {
		t.Fatal(err)
	}
	gpt, whisper := ModelKey("openai-1", "gpt-test"), ModelKey("groq-1", "whisper")
	want := Report{
		Summary: Totals{Requests: 23, InputTokens: 2110, CachedInputTokens: 840, OutputTokens: 635, AudioSeconds: 90.5},
		Models: []ModelUsage{
			{ProviderID: "openai-1", Model: "gpt-test", Totals: Totals{Requests: 22, InputTokens: 2110, CachedInputTokens: 840, OutputTokens: 635}},
			{ProviderID: "groq-1", Model: "whisper", Totals: Totals{Requests: 1, AudioSeconds: 90.5}},
		},
		Features: []FeatureUsage{
			{Feature: FeatureSubtitleTranslation, Models: []string{"gpt-test"}, Totals: Totals{Requests: 21, InputTokens: 2100, CachedInputTokens: 840, OutputTokens: 630}},
			{Feature: FeatureMetadataTranslation, Models: []string{"gpt-test"}, Totals: Totals{Requests: 1, InputTokens: 10, OutputTokens: 5}},
			{Feature: FeatureTranscription, Models: []string{"whisper"}, Totals: Totals{Requests: 1, AudioSeconds: 90.5}},
		},
		Points: []DayUsage{
			{Date: "2026-11-30", InputTokens: 2000, OutputTokens: 600,
				TokensByModel: map[string]int64{gpt: 2600}, TokensByFeature: map[Feature]int64{FeatureSubtitleTranslation: 2600}},
			{Date: "2026-12-01", InputTokens: 110, OutputTokens: 35,
				TokensByModel:   map[string]int64{gpt: 145, whisper: 0},
				TokensByFeature: map[Feature]int64{FeatureSubtitleTranslation: 130, FeatureMetadataTranslation: 15, FeatureTranscription: 0}},
		},
	}
	if !reflect.DeepEqual(report, want) {
		t.Errorf("full report =\n%+v\nwant\n%+v", report, want)
	}
}
