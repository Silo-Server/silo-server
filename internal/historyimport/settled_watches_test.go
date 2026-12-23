package historyimport

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

type writeTracer struct{ statements atomic.Int32 }

func (w *writeTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if strings.Contains(data.SQL, "user_watch_progress") || strings.Contains(data.SQL, "user_watch_history") {
		w.statements.Add(1)
	}
	return ctx
}

func (*writeTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// Importing a source again reads its whole history back. The plays Silo holds
// cost one read for the batch, and every record Silo lacks is still written: a
// rewatch, a play whose history row is gone, and an unfinished one.
func TestReimportWritesOnlyChangedRecordsDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	config, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	tracer := &writeTracer{}
	config.ConnConfig.Tracer = tracer
	ctx := t.Context()
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	p := fmt.Sprintf("settled-%d-", time.Now().UnixNano())
	var userID int
	if err := pool.QueryRow(ctx, `INSERT INTO users (username, role) VALUES ($1, 'user') RETURNING id`, p).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, userID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id LIKE $1 || '%'`, p)
	})
	const profileID, records = "p1", 40
	provider := pgstore.NewPostgresProvider(pool)
	store, err := provider.ForUser(ctx, userID)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.CreateProfile(ctx, userstore.Profile{ID: profileID, Name: "Viewer"}); err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 3, 1, 20, 0, 0, 0, time.UTC)
	batch := RecordBatch{}
	for i := range records {
		id := fmt.Sprintf("%s%d", p, i)
		if _, err := pool.Exec(ctx, `INSERT INTO media_items (content_id, type, title, tmdb_id, status) VALUES ($1, 'movie', $1, $1, 'matched')`, id); err != nil {
			t.Fatal(err)
		}
		watched := at.Add(time.Duration(i) * time.Hour)
		batch.Records = append(batch.Records, Record{Kind: KindMovie, TMDBID: id, Played: true, DurationSeconds: 7200, UpdatedAt: watched, LastPlayedAt: &watched})
	}
	if _, err := pool.Exec(ctx, `INSERT INTO history_import_runs (id, user_id, profile_id, source_type, connection_mode, status)
		VALUES ($1, $2, $3, 'plex', 'custom', 'running')`, p, userID, profileID); err != nil {
		t.Fatal(err)
	}
	service := NewService(ctx, NewRepository(pool, nil), provider)
	run := func() (ExecutionSummary, int32) {
		t.Helper()
		summary := ExecutionSummary{}
		applier := runApplier{service: service, claim: RunClaim{RunID: p}, run: &Run{ID: p, UserID: userID, ProfileID: profileID}, summary: &summary, hiddenWarningAt: -1}
		before := tracer.statements.Load()
		if err := applier.apply(ctx, batch); err != nil {
			t.Fatal(err)
		}
		if len(summary.Warnings) != 0 {
			t.Fatalf("warnings: %v", summary.Warnings)
		}
		return summary, tracer.statements.Load() - before
	}
	if first, _ := run(); first.ProgressUpdated != records || first.HistoryCreated != records {
		t.Fatalf("first import = %+v", first)
	}
	again, statements := run()
	if again.Matched != records || again.Skipped != records || again.ProgressUpdated != 0 || again.HistoryCreated != 0 {
		t.Fatalf("unchanged import = %+v", again)
	}
	if statements != 1 {
		t.Errorf("unchanged import made %d watch-state statements, want 1", statements)
	}

	rewatched := at.Add(1000 * time.Hour)
	batch.Records[0].UpdatedAt, batch.Records[0].LastPlayedAt = rewatched, &rewatched
	if _, err := pool.Exec(ctx, `DELETE FROM user_watch_history WHERE user_id = $1 AND media_item_id = $2`, userID, p+"1"); err != nil {
		t.Fatal(err)
	}
	batch.Records[2].Played, batch.Records[2].LastPlayedAt = false, nil
	batch.Records[2].PositionSeconds, batch.Records[2].UpdatedAt = 600, rewatched
	changed, _ := run()
	if changed.ProgressUpdated != 2 || changed.HistoryCreated != 2 || changed.Skipped != records-2 {
		t.Fatalf("changed import = %+v, want the rewatch and resume point in progress and the rewatch and lost play in history", changed)
	}
}
