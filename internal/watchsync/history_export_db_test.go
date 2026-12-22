package watchsync

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

type historyExportRow struct {
	mediaItemID, key, status string
	attempts                 int
	// version changes when the row is rewritten or locked.
	version string
}

func readHistoryExportRows(t *testing.T, repo *PostgresRepository, connectionID string) map[string]historyExportRow {
	t.Helper()
	rows, err := repo.pool.Query(t.Context(), `
		SELECT history_id, media_item_id, provider_item_key, status, attempt_count,
			concat_ws('/', ctid, xmin, xmax, updated_at)
		FROM watch_provider_history_exports WHERE connection_id = $1`, connectionID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	got := map[string]historyExportRow{}
	for rows.Next() {
		var id string
		var r historyExportRow
		if err := rows.Scan(&id, &r.mediaItemID, &r.key, &r.status, &r.attempts, &r.version); err != nil {
			t.Fatal(err)
		}
		got[id] = r
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return got
}

// A sync offers a connection's whole history every time. Exports that are done
// and would not change are neither rewritten nor locked, a settled export or one
// out of attempts keeps its status, and a play listed twice does not fail the
// batch.
func TestUpsertHistoryExportsDB(t *testing.T) {
	ctx := t.Context()
	repo, conn, now := newSyncStateTestConnection(t)
	export := func(historyID, key, status string) HistoryExport {
		return HistoryExport{ConnectionID: conn.ID, HistoryID: historyID, MediaItemID: testMovieMediaID,
			WatchedAt: now, ProviderItemKey: key, Status: status}
	}
	upsert := func(exports []HistoryExport) {
		t.Helper()
		if err := repo.UpsertHistoryExports(ctx, exports); err != nil {
			t.Fatal(err)
		}
	}

	// More plays than one statement takes, before and after a repeat of an early
	// one cuts the first batch short.
	const plays = maxHistoryExportUpsert + 11
	var history []HistoryExport
	for i := range plays {
		history = append(history, export(fmt.Sprintf("play-%04d", i), "tmdb:1", historyExportStatusPending))
	}
	repeat := export("play-0000", "tmdb:2", historyExportStatusRemotePresent)
	repeat.MediaItemID = "movie-repeat"
	upsert(append(history[:10:10], append([]HistoryExport{repeat}, history[10:]...)...))
	stored := readHistoryExportRows(t, repo, conn.ID)
	if len(stored) != plays {
		t.Fatalf("stored %d exports, want %d", len(stored), plays)
	}
	if got := stored["play-0000"]; got.mediaItemID != testMovieMediaID || got.key != "tmdb:2" || got.status != historyExportStatusRemotePresent {
		t.Fatalf("repeated export = %+v, want the first one's media item with the last one's key and status", got)
	}

	// play-0001..0005 hold every way an export stops being plainly pending. The
	// rest were sent, as most of a synced history is.
	if _, err := repo.pool.Exec(ctx, `UPDATE watch_provider_history_exports SET status = 'sent', attempt_count = 1
		WHERE connection_id = $1 AND history_id > 'play-0005'`, conn.ID); err != nil {
		t.Fatal(err)
	}
	for i, state := range []struct {
		status   string
		attempts int
	}{
		{historyExportStatusSent, 1},
		{historyExportStatusSatisfiedByScrobble, 0},
		{historyExportStatusNotFound, 1},
		{historyExportStatusFailed, 5},
		{historyExportStatusFailed, 4},
	} {
		if _, err := repo.pool.Exec(ctx, `UPDATE watch_provider_history_exports SET status = $3, attempt_count = $4
			WHERE connection_id = $1 AND history_id = $2`, conn.ID, history[i+1].HistoryID, state.status, state.attempts); err != nil {
			t.Fatal(err)
		}
	}
	before := readHistoryExportRows(t, repo, conn.ID)
	history[1].ProviderItemKey = "tmdb:3"
	history[plays-1].ProviderItemKey = "tmdb:3"
	upsert(history)
	after := readHistoryExportRows(t, repo, conn.ID)

	// play-0000 returns to the listed key and status, play-0001 and play-1010,
	// which is past the first batch, only take their new key, and play-0005 still
	// has attempts left, so it is pending again.
	changed := map[string]historyExportRow{
		"play-0000": {testMovieMediaID, "tmdb:1", historyExportStatusPending, 0, ""},
		"play-0001": {testMovieMediaID, "tmdb:3", historyExportStatusSent, 1, ""},
		"play-0005": {testMovieMediaID, "tmdb:1", historyExportStatusPending, 4, ""},
		"play-1010": {testMovieMediaID, "tmdb:3", historyExportStatusSent, 1, ""},
	}
	for id, was := range before {
		got := after[id]
		want, ok := changed[id]
		if !ok {
			if got != was {
				t.Errorf("unchanged export %s was written: %+v, then %+v", id, was, got)
			}
			continue
		}
		if got.version == was.version {
			t.Errorf("changed export %s was not written", id)
		}
		if got.version = ""; got != want {
			t.Errorf("export %s = %+v, want %+v", id, got, want)
		}
	}
}

// startBlockedHistoryExportUpsert upserts exports in the background and returns
// once the upsert waits for a lock blockerPID holds.
func startBlockedHistoryExportUpsert(ctx context.Context, t *testing.T, repo *PostgresRepository, exports []HistoryExport, blockerPID int) <-chan error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- repo.UpsertHistoryExports(ctx, exports) }()
	for waiting := false; !waiting; {
		select {
		case err := <-done:
			t.Fatalf("the upsert did not wait for the other writer (error %v)", err)
		case <-time.After(5 * time.Millisecond):
		}
		// Matches the upsert, so another blocked query cannot end the wait.
		if err := repo.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity
			WHERE $1 = ANY(pg_blocking_pids(pid)) AND query LIKE '%INSERT INTO watch_provider_history_exports%')`, blockerPID).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
	}
	return done
}

// A sync offers a play while a live export is writing that it was sent. The sync
// waits for that write, so the pending list it reads next leaves the play out.
// It cannot wait for a provider call that is still running.
func TestUpsertHistoryExportsWaitsForSettlingWriterDB(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	repo, conn, now := newSyncStateTestConnection(t)
	exports := []HistoryExport{{ConnectionID: conn.ID, HistoryID: testWatchHistoryID, MediaItemID: testMovieMediaID,
		WatchedAt: now, ProviderItemKey: "tmdb:1", Status: historyExportStatusPending}}
	if err := repo.UpsertHistoryExports(ctx, exports); err != nil {
		t.Fatal(err)
	}

	live, err := repo.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = live.Rollback(context.Background()) }()
	var livePID int
	if err := live.QueryRow(ctx, `UPDATE watch_provider_history_exports SET status = 'sent', attempt_count = 1
		WHERE connection_id = $1 RETURNING pg_backend_pid()`, conn.ID).Scan(&livePID); err != nil {
		t.Fatal(err)
	}

	synced := startBlockedHistoryExportUpsert(ctx, t, repo, exports, livePID)
	if err := live.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-synced; err != nil {
		t.Fatal(err)
	}
	pending, err := repo.ListPendingHistoryExports(ctx, conn.ID, HistoryExportCursor{}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 0 {
		t.Fatalf("pending after the live export settled = %+v, want none", pending)
	}
}

// A disconnect holds the connection when a batch updates one of its plays and
// adds another. The batch waits before it locks any play, so the disconnect can
// remove them all and neither one ends in a deadlock.
func TestUpsertHistoryExportsWaitsForDisconnectDB(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	repo, conn, now := newSyncStateTestConnection(t)
	var exports []HistoryExport
	for _, id := range []string{"play-1", "play-2"} {
		exports = append(exports, HistoryExport{ConnectionID: conn.ID, HistoryID: id, MediaItemID: testMovieMediaID,
			WatchedAt: now, ProviderItemKey: "tmdb:1", Status: historyExportStatusPending})
	}
	if err := repo.UpsertHistoryExports(ctx, exports[:1]); err != nil {
		t.Fatal(err)
	}

	disconnect, err := repo.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = disconnect.Rollback(context.Background()) }()
	var disconnectPID int
	if err := disconnect.QueryRow(ctx, `SELECT pg_backend_pid() FROM watch_provider_connections
		WHERE id = $1 FOR UPDATE`, conn.ID).Scan(&disconnectPID); err != nil {
		t.Fatal(err)
	}
	synced := startBlockedHistoryExportUpsert(ctx, t, repo, exports, disconnectPID)
	if _, err := disconnect.Exec(ctx, `DELETE FROM watch_provider_connections WHERE id = $1`, conn.ID); err != nil {
		t.Fatalf("disconnect: %v", err)
	}
	if err := disconnect.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	var pgErr *pgconn.PgError
	if err := <-synced; !errors.As(err, &pgErr) || pgErr.Code != "23503" {
		t.Fatalf("upsert after the disconnect = %v, want a foreign key violation", err)
	}
}

// Plays marked watched together share a time. When the provider takes fewer than
// were marked, the first ones the caller listed go out now.
func TestListPendingHistoryExportsByHistoryIDsKeepsCallerOrderDB(t *testing.T) {
	ctx := t.Context()
	repo, conn, now := newSyncStateTestConnection(t)
	marked := []string{"play-c", "play-a", "play-d", "play-b"}
	var exports []HistoryExport
	for _, id := range marked {
		exports = append(exports, HistoryExport{ConnectionID: conn.ID, HistoryID: id, MediaItemID: testMovieMediaID,
			WatchedAt: now, ProviderItemKey: "tmdb:1", Status: historyExportStatusPending})
	}
	if err := repo.UpsertHistoryExports(ctx, exports); err != nil {
		t.Fatal(err)
	}
	pending, err := repo.ListPendingHistoryExportsByHistoryIDs(ctx, conn.ID, marked, 2)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, export := range pending {
		got = append(got, export.HistoryID)
	}
	if !slices.Equal(got, marked[:2]) {
		t.Fatalf("pending = %v, want %v", got, marked[:2])
	}
}
