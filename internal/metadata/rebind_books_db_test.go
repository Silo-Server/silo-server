package metadata

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

// Match finds that two ebooks are one. Their books' state moves by the books'
// rules, with the earliest date and place, and someone who sets a favorite on
// the one that goes away meanwhile gets no error. Skips unless
// SILO_TEST_DATABASE_URL is set.
func TestMatchMergesBookStateDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	exec := func(sql string, args ...any) {
		t.Helper()
		_, err := pool.Exec(ctx, sql, args...)
		must(err)
	}
	prefix := fmt.Sprintf("match-books-%d", time.Now().UnixNano())
	from, to := prefix+"-a", prefix+"-b"
	var user int
	must(pool.QueryRow(ctx, `INSERT INTO users (username, role) VALUES ($1, 'user') RETURNING id`, prefix).Scan(&user))
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, user)
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id LIKE $1 || '%'`, prefix)
	})
	exec(`INSERT INTO user_profiles (user_id, id, name) VALUES ($1, 'p', 'Reader')`, user)
	exec(`INSERT INTO media_items (content_id, type, status, title) VALUES ($1, 'ebook', 'unmatched', 'One'), ($2, 'ebook', 'matched', 'One')`, from, to)
	exec(`INSERT INTO user_watchlist (user_id, profile_id, media_item_id, added_at, sort_index) VALUES ($1, 'p', $2, '2026-01-01', 2), ($1, 'p', $3, '2026-01-07', 7)`, user, from, to)
	exec(`INSERT INTO user_favorites (user_id, profile_id, media_item_id) VALUES ($1, 'p', $2)`, user, from)

	// The merge stops at the watchlist entry it is about to move, and only then
	// the favorite is set again.
	gate, err := pool.Begin(ctx)
	must(err)
	defer func() { _ = gate.Rollback(context.Background()) }()
	_, err = gate.Exec(ctx, `SELECT 1 FROM user_watchlist WHERE user_id = $1 FOR UPDATE`, user)
	must(err)
	waitingFor := func(pid uint32) (waiting uint32) {
		t.Helper()
		for ; waiting == 0; time.Sleep(2 * time.Millisecond) { //nolint:forbidigo // polls pg_blocking_pids, which cannot be waited on
			must(pool.QueryRow(ctx, `SELECT COALESCE((SELECT pid FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid)) LIMIT 1), 0)`, pid).Scan(&waiting))
		}
		return waiting
	}
	merged, set := make(chan error, 1), make(chan error, 1)
	go func() { merged <- (&MetadataService{dbPool: pool}).rebindItemOnto(ctx, from, to, false, false) }()
	merge := waitingFor(gate.Conn().PgConn().PID())
	store, err := pgstore.NewPostgresProvider(pool).ForUser(ctx, user)
	must(err)
	go func() {
		_, err := store.AddFavorite(ctx, "p", from)
		set <- err
	}()
	waitingFor(merge)
	must(gate.Commit(ctx))
	if mergeErr, setErr := <-merged, <-set; mergeErr != nil || setErr != nil {
		t.Fatalf("merge = %v, favorite = %v", mergeErr, setErr)
	}

	var watchlist, favorites string
	must(pool.QueryRow(ctx, `SELECT string_agg(media_item_id || ' ' || to_char(added_at, 'YYYY-MM-DD') || ' at ' || sort_index, ', ') FROM user_watchlist WHERE user_id = $1`, user).Scan(&watchlist))
	must(pool.QueryRow(ctx, `SELECT string_agg(media_item_id, ', ') FROM user_favorites WHERE user_id = $1`, user).Scan(&favorites))
	if want := to + " 2026-01-01 at 2"; watchlist != want || favorites != to {
		t.Fatalf("watchlist = %q, favorites = %q; want %q and %q", watchlist, favorites, want, to)
	}
}
