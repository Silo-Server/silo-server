package metadata_test

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/artworkkey"
	"github.com/Silo-Server/silo-server/internal/metadata"
)

const (
	ladderCurrentPoster = "tmdb/movies/film/poster/original.wide.webp"
	ladderNewerPoster   = "tmdb/movies/film/poster/original.newer.webp"
	ladderOldPoster     = "tmdb/movies/film/poster/original.old.webp"
)

// confirmLadderBehind starts a confirmation once hold has run in a transaction of
// its own, waits until that transaction blocks it, runs meanwhile, commits, and
// returns whether the confirmation recorded the version.
func confirmLadderBehind(t *testing.T, pool *pgxpool.Pool, hold func(pgx.Tx) error, meanwhile func()) bool {
	t.Helper()
	ctx := t.Context()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if err := hold(tx); err != nil {
		t.Fatal(err)
	}
	// Something newer commits first, so that hold's transaction is old as well as
	// unseen.
	if _, err := pool.Exec(ctx, `UPDATE media_items SET title = title || '.' WHERE content_id = 'gone'`); err != nil {
		t.Fatal(err)
	}
	type outcome struct {
		confirmed bool
		err       error
	}
	done := make(chan outcome, 1)
	go func() {
		confirmed, err := metadata.NewImageLadderBackfillStateRepository(pool).ConfirmBackfilled(ctx, artworkkey.LadderVersion)
		done <- outcome{confirmed, err}
	}()
	for blocked := false; !blocked; {
		select {
		case got := <-done:
			t.Fatalf("the confirmation did not wait: %v, %v", got.confirmed, got.err)
		case <-time.After(10 * time.Millisecond):
		}
		if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid)))`,
			tx.Conn().PgConn().PID()).Scan(&blocked); err != nil {
			t.Fatal(err)
		}
	}
	meanwhile()
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	got := <-done
	if got.err != nil {
		t.Fatal(got.err)
	}
	return got.confirmed
}

// The confirmation that ends a backfill checks the whole catalog first, without
// the lock that every publication of artwork waits for, and under the lock only
// what was written since. Artwork without the new rung must keep the backfill
// open whether it was there before or an older server publishes it meanwhile, and
// publications must not wait for the whole-catalog check. A poster whose source
// is gone, here from the start, must not keep it open. The check reads the whole
// catalog, so the test has its own, and its steps follow one another.
func TestLadderBackfillConfirmationDB(t *testing.T) {
	ctx := t.Context()
	pool, err := pgxpool.NewWithConfig(ctx, scanCostClone(t))
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	state := metadata.NewImageLadderBackfillStateRepository(pool)
	exec := func(t *testing.T, sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	const publish = `UPDATE media_items SET poster_path = $1 WHERE content_id = 'film'`
	exec(t, `INSERT INTO artwork_revision_gc_candidates (original_path, image_type, object_keys, not_before) VALUES
		($1, 'poster', ARRAY['tmdb/movies/film/poster/w1000.wide.webp'], NOW()),
		($2, 'poster', ARRAY['tmdb/movies/film/poster/w1000.newer.webp'], NOW())`, ladderCurrentPoster, ladderNewerPoster)
	exec(t, `INSERT INTO media_items (content_id, type, title, poster_source_path, poster_path) VALUES
		('film', 'movie', 'Film', 'https://image.tmdb.org/t/p/original/film.jpg', $1),
		('gone', 'movie', 'Gone', 'https://image.tmdb.org/t/p/original/gone.jpg', 'tmdb/movies/gone/poster/original.old.webp')`, ladderCurrentPoster)
	exec(t, `INSERT INTO metadata_image_cache_jobs (target_type, target_content_id, series_id, source_path, provider_id,
			provider_content_id, content_type, image_type, status, next_attempt_at, last_error)
		VALUES ('item', 'gone', 'gone', 'https://image.tmdb.org/t/p/original/gone.jpg', 'tmdb', '1', 'movie', 'poster',
			'failed', NOW() + interval '100 years', 'unexpected status 404')`)

	t.Run("old artwork from before", func(t *testing.T) {
		defer exec(t, publish, ladderCurrentPoster)
		exec(t, publish, ladderOldPoster)
		if confirmed, err := state.ConfirmBackfilled(ctx, artworkkey.LadderVersion); err != nil || confirmed {
			t.Fatalf("confirmed = %v, %v with old artwork left, want it refused", confirmed, err)
		}
	})
	t.Run("old artwork published while it waits for the lock", func(t *testing.T) {
		defer exec(t, publish, ladderCurrentPoster)
		if confirmLadderBehind(t, pool, func(olderServer pgx.Tx) error {
			_, err := olderServer.Exec(ctx, publish, ladderOldPoster)
			return err
		}, func() {}) {
			t.Fatal("confirmed with old artwork published meanwhile, want it refused")
		}
	})
	t.Run("publications during the whole-catalog check", func(t *testing.T) {
		confirmLadderBehind(t, pool, func(tx pgx.Tx) error {
			// The whole-catalog check reads this table; a publication does not.
			_, err := tx.Exec(ctx, `LOCK TABLE metadata_image_cache_jobs IN ACCESS EXCLUSIVE MODE`)
			return err
		}, func() {
			tx, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(context.Background()) }()
			if _, err := tx.Exec(ctx, `SET LOCAL lock_timeout = '3s'`); err != nil {
				t.Fatal(err)
			}
			if _, err := tx.Exec(ctx, publish, ladderNewerPoster); err != nil {
				t.Fatalf("publishing artwork while the catalog is checked: %v", err)
			}
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
		})
	})
	t.Run("only a gone source left", func(t *testing.T) {
		remaining, err := metadata.NewImageCacheJobRepository(pool).HasLadderBackfillRemaining(ctx)
		if err != nil || remaining {
			t.Fatalf("remaining = %v, %v, want none", remaining, err)
		}
		exec(t, `UPDATE image_ladder_backfill_state SET backfilled_version = 0`)
		confirmed, err := state.ConfirmBackfilled(ctx, artworkkey.LadderVersion)
		if err != nil {
			t.Fatal(err)
		}
		recorded, err := state.Get(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if !confirmed || recorded.BackfilledVersion != artworkkey.LadderVersion {
			t.Fatalf("confirmed = %v, recorded version %d, want version %d", confirmed, recorded.BackfilledVersion, artworkkey.LadderVersion)
		}
	})
}
