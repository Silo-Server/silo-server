package catalog

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/models"
)

// A refresh that fetched an item's localization under its old identity can
// reach its write while a correction is committing the new identity and
// clearing the rows. The write waits for the correction and then stays out,
// so the previous title's text and artwork don't come back (#6039). A write
// for the identity the item holds lands as usual.
func TestUpsertForIdentitySkipsAReplacedIdentityDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	config, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	// The correction, the blocked write and the lock probe each hold a
	// connection at once.
	config.MaxConns = 4
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	id := "loc-identity-" + uuid.NewString()
	if _, err := pool.Exec(ctx, `INSERT INTO media_items (content_id, type, title, status, genres, tmdb_id)
		VALUES ($1, 'movie', 'Film', 'matched', '{}', '100')`, id); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = $1`, id) })
	repo := NewMediaItemLocalizationRepository(pool)
	stale := &models.MediaItemLocalization{ContentID: id, Language: "fr", Title: "Mauvais", LogoPath: "tmdb/movie/100/logo/original.webp"}
	if written, err := repo.UpsertForIdentity(ctx, stale, ItemIdentity{Tmdb: "100"}, false); err != nil || !written {
		t.Fatalf("write for the held identity: written=%v err=%v", written, err)
	}

	// The correction's identity write, still uncommitted.
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(ctx, `UPDATE media_items SET tmdb_id = '200' WHERE content_id = $1`, id); err != nil {
		t.Fatal(err)
	}
	if err := ClearLocalizedMatchTx(ctx, tx, id, false, false); err != nil {
		t.Fatal(err)
	}
	var correctionPID int32
	if err := tx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&correctionPID); err != nil {
		t.Fatal(err)
	}

	type result struct {
		written bool
		err     error
	}
	done := make(chan result, 1)
	go func() {
		written, err := repo.UpsertForIdentity(ctx, stale, ItemIdentity{Tmdb: "100"}, false)
		done <- result{written, err}
	}()
	// Commit only once the refresh's write waits on the correction's lock.
	deadline := time.Now().Add(10 * time.Second)
	for waiting := false; !waiting; {
		if time.Now().After(deadline) {
			t.Fatal("the write never waited on the correction's lock")
		}
		select {
		case r := <-done:
			t.Fatalf("the write finished before the correction committed: %+v", r)
		default:
		}
		if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity
			WHERE $1 = ANY(pg_blocking_pids(pid)))`, correctionPID).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		time.Sleep(5 * time.Millisecond) //nolint:forbidigo // polls pg_stat_activity until the write blocks; Postgres sends no event
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if r := <-done; r.err != nil || r.written {
		t.Fatalf("write for the replaced identity: written=%v err=%v", r.written, r.err)
	}
	got, err := repo.Get(ctx, id, "fr")
	if err != nil {
		t.Fatal(err)
	}
	if got.Title != "" || got.LogoPath != "" {
		t.Errorf("fr row after the correction = title %q logo %q, want both cleared", got.Title, got.LogoPath)
	}
}
