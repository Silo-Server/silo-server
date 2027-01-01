package api

import (
	"context"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	mediarequests "github.com/Silo-Server/silo-server/internal/requests"
	"github.com/Silo-Server/silo-server/internal/requests/titlelock"
)

// Taking a title off a watchlist drops the profile's follow even when another
// account's new request moves that follow between two of the title's TMDB IDs
// during the withdrawal. The title has no stored aliases here, as after its
// last watchlist entry went, so only the IDs the caller passes name it.
func TestWatchlistWithdrawDuringFollowTransferDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	userID, profileID := insertSyncedProfile(t, pool)
	otherUserID, otherProfileID := insertSyncedProfile(t, pool)

	const formerID, currentID = 920000600, 920000601
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_requests WHERE id IN ('withdraw-failed', 'withdraw-new')`)
	})
	if _, err := pool.Exec(ctx, `INSERT INTO media_requests (id, media_type, tmdb_id, title, status, outcome, requested_by_user_id)
		VALUES ('withdraw-failed', 'movie', $1, 'Moved', 'approved', 'failed', $2)`, formerID, otherUserID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO media_request_follows (media_type, tmdb_id, user_id, profile_id, request_id)
		VALUES ('movie', $1, $2, $3, 'withdraw-failed'), ('movie', $1, $4, $5, 'withdraw-failed')`,
		formerID, userID, profileID, otherUserID, otherProfileID); err != nil {
		t.Fatal(err)
	}

	// The move holds only the former ID's lock. A withdrawal that went through
	// the IDs one at a time would be done with the current one, and find
	// nothing under it, before it waited here.
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if err := titlelock.Lock(ctx, tx, "movie", []int{formerID}); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO media_requests (id, media_type, tmdb_id, title, status, outcome, requested_by_user_id)
		VALUES ('withdraw-new', 'movie', $1, 'Moved', 'pending', 'active', $2)`, currentID, otherUserID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `UPDATE media_request_follows SET request_id = 'withdraw-new', tmdb_id = $1
		WHERE request_id = 'withdraw-failed'`, currentID); err != nil {
		t.Fatal(err)
	}

	requests := watchlistSyncRequests{requests: mediarequests.NewService(mediarequests.NewRepository(pool, nil), nil, nil)}
	done := make(chan error, 1)
	go func() {
		done <- requests.WithdrawWatchlistTitle(ctx, userID, profileID, "movie", []int{currentID, formerID})
	}()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for waiting := false; !waiting; {
		select {
		case err := <-done:
			t.Fatalf("withdrawal finished before the follow moved: %v", err)
		case <-ctx.Done():
			t.Fatal("withdrawal did not wait for the move")
		case <-ticker.C:
			if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity
				WHERE datname = current_database() AND $1 = ANY(pg_blocking_pids(pid)))`,
				tx.Conn().PgConn().PID()).Scan(&waiting); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	rows, err := pool.Query(ctx, `SELECT user_id FROM media_request_follows WHERE request_id IN ('withdraw-failed', 'withdraw-new')`)
	if err != nil {
		t.Fatal(err)
	}
	left, err := pgx.CollectRows(rows, pgx.RowTo[int])
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(left, []int{otherUserID}) {
		t.Errorf("accounts still following = %v, want only the other account %d, not %d", left, otherUserID, userID)
	}
}
