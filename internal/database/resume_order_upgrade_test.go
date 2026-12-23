package database

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
	"github.com/Silo-Server/silo-server/migrations"
)

// Progress saved before resume_at existed is ordered by updated_at, which a
// history reset or a webhook's date can put ahead of the clock. The upgrade
// orders such a row at its own time, so the next expiry recovery applies
// instead of waiting for the clock to pass that date. The test role needs
// CREATEDB.
func TestUpgradeOrdersFutureDatedProgressAtTheUpgrade(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	name := fmt.Sprintf("silo_resume_order_%d", time.Now().UnixNano())
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{name}.Sanitize()); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if _, err := admin.Exec(context.Background(), "DROP DATABASE "+pgx.Identifier{name}.Sanitize()+" WITH (FORCE)"); err != nil {
			t.Error(err)
		}
	}()
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.Database = name
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	provider, err := newMigrationProvider(pool, migrations.FS, "sql")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = provider.Close() }()
	// The last migration before resume_at was added.
	if _, err := provider.UpTo(ctx, 20261212024311); err != nil {
		t.Fatal(err)
	}
	var userID int
	if err := pool.QueryRow(ctx, `INSERT INTO users (username, role) VALUES ('resume-order', 'user') RETURNING id`).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO user_profiles (id, user_id, name) VALUES ('profile', $1, 'Viewer')`, userID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO user_watch_progress (user_id, profile_id, media_item_id, position_seconds, duration_seconds, completed, updated_at)
		VALUES ($1, 'profile', 'movie', 900, 3600, FALSE, now() + interval '1 hour')`, userID); err != nil {
		t.Fatal(err)
	}
	if _, err := provider.Up(ctx); err != nil {
		t.Fatal(err)
	}

	store, err := pgstore.NewPostgresProvider(pool).ForUser(ctx, userID)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	expiry := userstore.PlaybackSample{SessionID: uuid.NewString(), Sequence: 1, AcceptedAt: now}
	if _, _, err := userstore.CommitPlaybackStop(ctx, store, userstore.PlaybackStopWrite{
		Entry: userstore.WatchHistoryEntry{
			ID: uuid.NewString(), ProfileID: "profile", MediaItemID: "movie",
			WatchedAt: now.Format(time.RFC3339), WatchedAtTime: now, DurationSeconds: 3600,
		},
		ReplayUntil:     now.Add(time.Hour),
		PositionSeconds: 300,
		Expiry:          &expiry,
	}); err != nil {
		t.Fatal(err)
	}
	got, err := store.GetProgress(ctx, "profile", "movie")
	if err != nil || got == nil || got.PositionSeconds != 300 {
		t.Fatalf("resume after an expiry over a future-dated row = %+v, %v; want 300", got, err)
	}
}
