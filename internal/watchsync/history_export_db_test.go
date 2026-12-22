package watchsync

import (
	"fmt"
	"testing"
)

// A sync offers a connection's whole history every time. Exports that would not
// change are neither rewritten nor locked, a settled export or one out of
// attempts keeps its status, and a play listed twice does not fail the batch.
func TestUpsertHistoryExportsDB(t *testing.T) {
	ctx := t.Context()
	repo, conn, now := newSyncStateTestConnection(t)
	export := func(historyID, key, status string) HistoryExport {
		return HistoryExport{ConnectionID: conn.ID, HistoryID: historyID, MediaItemID: testMovieMediaID,
			WatchedAt: now, ProviderItemKey: key, Status: status}
	}
	type row struct {
		mediaItemID, key, status string
		attempts                 int
		// version changes when the row is rewritten or locked.
		version string
	}
	read := func() map[string]row {
		t.Helper()
		rows, err := repo.pool.Query(ctx, `
			SELECT history_id, media_item_id, provider_item_key, status, attempt_count,
				concat_ws('/', ctid, xmin, xmax, updated_at)
			FROM watch_provider_history_exports WHERE connection_id = $1`, conn.ID)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		got := map[string]row{}
		for rows.Next() {
			var id string
			var r row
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
	upsert := func(exports []HistoryExport) {
		t.Helper()
		if err := repo.UpsertHistoryExports(ctx, exports); err != nil {
			t.Fatal(err)
		}
	}

	// More plays than one statement takes, with a repeat of an early one.
	const plays = maxHistoryExportUpsert + 1
	var history []HistoryExport
	for i := range plays {
		history = append(history, export(fmt.Sprintf("play-%04d", i), "tmdb:1", historyExportStatusPending))
	}
	repeat := export("play-0000", "tmdb:2", historyExportStatusRemotePresent)
	repeat.MediaItemID = "movie-repeat"
	upsert(append(history[:10:10], append([]HistoryExport{repeat}, history[10:]...)...))
	stored := read()
	if len(stored) != plays {
		t.Fatalf("stored %d exports, want %d", len(stored), plays)
	}
	if got := stored["play-0000"]; got.mediaItemID != testMovieMediaID || got.key != "tmdb:2" || got.status != historyExportStatusRemotePresent {
		t.Fatalf("repeated export = %+v, want the first one's media item with the last one's key and status", got)
	}

	// play-0001..0005 hold every way an export stops being plainly pending.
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
	before := read()
	history[1].ProviderItemKey = "tmdb:3"
	upsert(history)
	after := read()

	// play-0000 returns to the listed key and status, play-0001 only takes its
	// new key, and play-0005 still has attempts left, so it is pending again.
	changed := map[string]row{
		"play-0000": {testMovieMediaID, "tmdb:1", historyExportStatusPending, 0, ""},
		"play-0001": {testMovieMediaID, "tmdb:3", historyExportStatusSent, 1, ""},
		"play-0005": {testMovieMediaID, "tmdb:1", historyExportStatusPending, 4, ""},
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
