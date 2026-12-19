package userdb

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

// ClearResumePosition must only move a row's timestamps forward. The Jellyfin
// path stores fractional seconds, which a whole-second clear in the same second
// sorts after as text although it is earlier (issue #2134 review).
func TestClearResumePositionNeverMovesTimestampsBack(t *testing.T) {
	const updatedAt, eventAt = "2026-10-14T23:48:50.220Z", "2026-10-14T23:48:50.220123456Z"
	for _, tc := range []struct {
		name                       string
		at                         time.Time
		wantUpdatedAt, wantEventAt string
	}{
		{"same second as a fractional write", time.Date(2026, 10, 14, 23, 48, 50, 900_000_000, time.UTC), updatedAt, eventAt},
		{"a later second", time.Date(2026, 10, 14, 23, 48, 51, 0, time.UTC), "2026-10-14T23:48:51Z", "2026-10-14T23:48:51Z"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := newSchemaDB(t)
			if _, err := db.Exec(`
				INSERT INTO watch_progress (profile_id, media_item_id, position_seconds, duration_seconds, completed, updated_at, event_at)
				VALUES ('p1', 'm1', 600, 5400, 0, ?, ?)`, updatedAt, eventAt); err != nil {
				t.Fatalf("seed progress: %v", err)
			}
			var seqBefore int64
			if err := db.QueryRow(`SELECT synced_seq FROM watch_progress WHERE profile_id = 'p1' AND media_item_id = 'm1'`).Scan(&seqBefore); err != nil {
				t.Fatalf("read seq: %v", err)
			}

			cleared, err := ClearResumePosition(db, "p1", "m1", tc.at)
			if err != nil || !cleared {
				t.Fatalf("ClearResumePosition = %v, %v; want cleared", cleared, err)
			}

			var position float64
			var gotUpdatedAt, gotEventAt string
			var seqAfter int64
			if err := db.QueryRow(`
				SELECT position_seconds, updated_at, event_at, synced_seq
				FROM watch_progress WHERE profile_id = 'p1' AND media_item_id = 'm1'`).Scan(&position, &gotUpdatedAt, &gotEventAt, &seqAfter); err != nil {
				t.Fatalf("read progress: %v", err)
			}
			if position != 0 || gotUpdatedAt != tc.wantUpdatedAt || gotEventAt != tc.wantEventAt {
				t.Fatalf("after clear: position %v, updated_at %q, event_at %q; want 0, %q, %q", position, gotUpdatedAt, gotEventAt, tc.wantUpdatedAt, tc.wantEventAt)
			}
			if seqAfter <= seqBefore {
				t.Fatalf("synced_seq = %d, want past %d so delta sync carries the clear", seqAfter, seqBefore)
			}
		})
	}
}

// TestExpiryStopKeepsAFractionalWriteInTheCutoffSecond pins that an expiry
// keeps a row written in its cutoff's second when that row's timestamp carries
// fractional seconds, as the Jellyfin-compat writer stores it (#6122).
func TestExpiryStopKeepsAFractionalWriteInTheCutoffSecond(t *testing.T) {
	db := newSchemaDB(t)
	store := NewSQLiteUserStore(db)
	ctx := t.Context()
	if _, err := db.ExecContext(ctx, `INSERT INTO watch_progress (profile_id, media_item_id, position_seconds, duration_seconds, completed, updated_at)
		VALUES ('p-1', 'episode-1', 0, 600, 1, '2026-12-01T01:43:49.325Z')`); err != nil {
		t.Fatal(err)
	}
	if _, _, err := userstore.CommitPlaybackStop(ctx, store, userstore.PlaybackStopWrite{
		Entry:           userstore.WatchHistoryEntry{ID: "expired-stop", ProfileID: "p-1", MediaItemID: "episode-1", DurationSeconds: 600},
		ReplayUntil:     time.Now().Add(time.Hour),
		PositionSeconds: 300,
		Expiry:          &userstore.PlaybackSample{SessionID: "session", Sequence: 1, AcceptedAt: time.Date(2026, 12, 1, 1, 43, 49, 100_000_000, time.UTC)},
	}); err != nil {
		t.Fatal(err)
	}
	progress, err := store.GetProgress(ctx, "p-1", "episode-1")
	if err != nil || progress == nil || progress.PositionSeconds != 0 || !progress.Completed {
		t.Fatalf("progress = %+v, %v; want the newer finished row kept", progress, err)
	}
}

func TestExpiryRecoversSQLiteProgressAfterHintFailure(t *testing.T) {
	ctx := t.Context()
	db := newSchemaDB(t)
	store := NewSQLiteUserStore(db)
	if _, err := db.ExecContext(ctx, `
		INSERT INTO watch_progress (profile_id, media_item_id, position_seconds, duration_seconds, completed, updated_at, last_file_id)
		VALUES ('p', 'movie', 180, 1800, 0, '2026-01-01T00:00:00Z', 1);
		CREATE TRIGGER fail_hints BEFORE UPDATE OF last_file_id ON watch_progress
		BEGIN SELECT RAISE(ABORT, 'hint failure'); END;`); err != nil {
		t.Fatal(err)
	}
	hints := userstore.VersionHints{FileID: 2}
	sample := userstore.PlaybackSample{SessionID: "session", Sequence: 1, AcceptedAt: time.Now().Add(-time.Minute)}
	if _, _, err := userstore.WritePlaybackProgress(ctx, store, sample, "p", "movie", 300, 1800, userstore.ProgressThresholds{}, hints); err == nil {
		t.Fatal("expected the hint update to fail")
	}
	if _, err := db.ExecContext(ctx, "DROP TRIGGER fail_hints"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := userstore.CommitPlaybackStop(ctx, store, userstore.PlaybackStopWrite{
		Entry:       userstore.WatchHistoryEntry{ID: "stop", ProfileID: "p", MediaItemID: "movie", DurationSeconds: 1800},
		ReplayUntil: time.Now().Add(time.Hour), PositionSeconds: 300, Hints: hints, Expiry: &sample,
	}); err != nil {
		t.Fatal(err)
	}
	got, err := store.GetProgress(ctx, "p", "movie")
	if err != nil || got == nil || got.PositionSeconds != 300 || got.LastFileID == nil || *got.LastFileID != 2 {
		t.Fatalf("progress after expiry = %+v, %v, want file 2 at 300 seconds", got, err)
	}
}

func TestClearResumePositionFencesEarlierSamples(t *testing.T) {
	ctx := t.Context()
	store := NewSQLiteUserStore(newSchemaDB(t))
	// The API clock trails the attempt store. A clear must still win over
	// the sample it just removed, even when the client retries that sample.
	accepted := time.Now().Add(time.Minute)
	sample := userstore.PlaybackSample{SessionID: "session", Sequence: 1, AcceptedAt: accepted}
	write := func() {
		t.Helper()
		if _, _, err := store.WriteSequencedPlaybackProgress(ctx, sample, "p", "movie", 300, 1800, userstore.ProgressThresholds{}, userstore.VersionHints{}); err != nil {
			t.Fatal(err)
		}
	}
	write()
	if cleared, err := store.ClearResumePosition(ctx, "p", "movie", accepted.Add(-time.Second)); err != nil || !cleared {
		t.Fatalf("clear = %t, %v", cleared, err)
	}
	write()
	if got, err := store.GetProgress(ctx, "p", "movie"); err != nil || got == nil || got.PositionSeconds != 0 {
		t.Fatalf("replay restored cleared position: %+v, %v", got, err)
	}
}

func TestSyncProgressUsesAttemptClock(t *testing.T) {
	ctx := t.Context()
	store := NewSQLiteUserStore(newSchemaDB(t))
	// Simulate a database clock behind the API. The newer native seek
	// should still replace an earlier sync on the same item.
	at := time.Now().Add(-time.Minute)
	store.playbackClock = func(context.Context) (time.Time, error) {
		t.Fatal("below-minimum progress should not need a clock lookup")
		return time.Time{}, nil
	}
	if err := store.UpdateProgress(ctx, "p", "movie", 1, 1800, userstore.ProgressThresholds{}); err != nil {
		t.Fatal(err)
	}
	store.playbackClock = func(context.Context) (time.Time, error) { return at, nil }
	if err := store.UpdateProgress(ctx, "p", "movie", 900, 1800, userstore.ProgressThresholds{}); err != nil {
		t.Fatal(err)
	}
	sample := userstore.PlaybackSample{SessionID: "session", Sequence: 1, AcceptedAt: at.Add(time.Second)}
	written, _, err := store.WriteSequencedPlaybackProgress(ctx, sample, "p", "movie", 300, 1800, userstore.ProgressThresholds{}, userstore.VersionHints{})
	if err != nil || !written {
		t.Fatalf("newer seek written = %t, %v", written, err)
	}

	// A device event between the two clocks is in the future for the
	// attempt store, even though it looks old to the API server.
	if ok, err := store.SetProgressIfNewer(ctx, "p", "offline", 900, 1800, false, at.Add(30*time.Second)); err != nil || !ok {
		t.Fatalf("offline update = %t, %v", ok, err)
	}
	written, _, err = store.WriteSequencedPlaybackProgress(ctx, sample, "p", "offline", 300, 1800, userstore.ProgressThresholds{}, userstore.VersionHints{})
	if err != nil || !written {
		t.Fatalf("seek after offline update = %t, %v", written, err)
	}

	// A clear on the same tick as an explicit write must retain its
	// ordering time even when the history cutoff lifts the visible date.
	if err := store.ClearWatchedState(ctx, "p", []string{"episode"}, at.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := store.SetProgress(ctx, "p", "episode", 900, 1800, userstore.ProgressThresholds{}); err != nil {
		t.Fatal(err)
	}
	if cleared, err := store.ClearResumePosition(ctx, "p", "episode", at); err != nil || !cleared {
		t.Fatalf("clear = %t, %v", cleared, err)
	}
	written, _, err = store.WriteSequencedPlaybackProgress(ctx, sample, "p", "episode", 300, 1800, userstore.ProgressThresholds{}, userstore.VersionHints{})
	if err != nil || !written {
		t.Fatalf("seek after clear written = %t, %v", written, err)
	}
}

func TestPlaybackClockAllowsInterveningHeartbeat(t *testing.T) {
	for _, action := range []string{"sync", "stop"} {
		t.Run(action, func(t *testing.T) {
			ctx := t.Context()
			db, err := sql.Open("sqlite3", "file:"+filepath.Join(t.TempDir(), "progress.db")+"?_journal_mode=WAL&_busy_timeout=0")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			if err := InitSchema(db); err != nil {
				t.Fatal(err)
			}
			store := NewSQLiteUserStore(db)
			at := time.Now()
			sample := userstore.PlaybackSample{SessionID: "other", Sequence: 1, AcceptedAt: at}
			heartbeat := func() (bool, error) {
				written, _, err := store.WriteSequencedPlaybackProgress(ctx, sample, "p", "movie", 900, 1800, userstore.ProgressThresholds{}, userstore.VersionHints{})
				return written, err
			}
			// The clock response stalls after sampling. Another connection must
			// be able to commit a newer heartbeat before that response arrives.
			first := true
			store.playbackClock = func(context.Context) (time.Time, error) {
				if first {
					first = false
					if written, err := heartbeat(); err != nil || !written {
						t.Fatalf("heartbeat during clock lookup = %t, %v", written, err)
					}
					return at.Add(-time.Second), nil
				}
				return at.Add(time.Second), nil
			}
			if action == "sync" {
				err = store.UpdateProgress(ctx, "p", "movie", 300, 1800, userstore.ProgressThresholds{})
			} else {
				_, _, err = store.CommitPlaybackStop(ctx, userstore.PlaybackStopWrite{
					Entry:       userstore.WatchHistoryEntry{ID: "stop", ProfileID: "p", MediaItemID: "movie", DurationSeconds: 1800},
					ReplayUntil: at.Add(time.Hour), PositionSeconds: 300,
				})
			}
			if err != nil {
				t.Fatal(err)
			}
			if written, err := heartbeat(); err != nil || written {
				t.Fatalf("replayed heartbeat replaced %s = %t, %v", action, written, err)
			}
			got, err := store.GetProgress(ctx, "p", "movie")
			if err != nil || got == nil || got.PositionSeconds != 300 {
				t.Fatalf("after %s and replay: got %+v, %v, want 300", action, got, err)
			}
		})
	}
}

func TestParentFavoriteWithoutProgressClock(t *testing.T) {
	store := NewSQLiteUserStore(newSchemaDB(t))
	store.playbackClock = func(context.Context) (time.Time, error) { return time.Time{}, context.DeadlineExceeded }
	ctx := t.Context()
	if err := store.ApplyJellycompatParent(ctx, "p", userstore.JellycompatParentEdit{Played: true, MediaItemID: "series", IsFavorite: true}); err != nil {
		t.Fatal(err)
	}
	if fav, err := store.IsFavorite(ctx, "p", "series"); err != nil || !fav {
		t.Fatalf("favorite = %t, %v", fav, err)
	}
}

func TestHistoricalSyncAcrossStoreLookups(t *testing.T) {
	ctx := t.Context()
	now := time.Now()
	calls := 0
	provider := NewSQLiteProvider(NewUserDBPool(PoolConfig{DataDir: t.TempDir()})).WithPlaybackClock(func(context.Context) (time.Time, error) {
		calls++
		if calls > 1 {
			return time.Time{}, context.DeadlineExceeded
		}
		return now, nil
	})
	t.Cleanup(func() { _ = provider.Close() })
	for _, item := range []string{"first", "second"} {
		store, err := provider.ForUser(ctx, 1)
		if err != nil {
			t.Fatal(err)
		}
		ok, err := store.SetProgressIfNewer(ctx, "p", item, 300, 1800, false, now.Add(-time.Hour))
		if err != nil || !ok {
			t.Fatalf("%s historical sync = %t, %v", item, ok, err)
		}
	}
}

func TestExpiryAfterLegacyFractionalWrite(t *testing.T) {
	db := newSchemaDB(t)
	store := NewSQLiteUserStore(db)
	ctx := t.Context()
	at := time.Now().UTC().Truncate(time.Second)
	for _, ms := range []int{0, 200, 600} {
		item := time.Duration(ms).String()
		_, err := db.Exec("INSERT INTO watch_progress (profile_id,media_item_id,position_seconds,duration_seconds,completed,updated_at) VALUES ('p',?,800,1800,0,?)", item, at.Add(time.Duration(ms)*time.Millisecond).Format(time.RFC3339Nano))
		if err != nil {
			t.Fatal(err)
		}
		sample := userstore.PlaybackSample{SessionID: "session", Sequence: 1, AcceptedAt: at.Add(500 * time.Millisecond)}
		written, _, err := store.WriteSequencedPlaybackProgress(ctx, sample, "p", item, 300, 1800, userstore.ProgressThresholds{}, userstore.VersionHints{})
		if err != nil || written != (ms == 200) {
			t.Errorf("old row at %d ms, seek at 500 ms: written=%t, %v", ms, written, err)
		}
	}
}

func TestLegacyHeartbeatCompletesOnlyItsOwnPosition(t *testing.T) {
	ctx := t.Context()
	store := NewSQLiteUserStore(newSchemaDB(t))
	sample := userstore.PlaybackSample{SessionID: "legacy", Sequence: 1}
	write := func(threshold int) {
		t.Helper()
		_, _, err := store.WriteSequencedPlaybackProgress(ctx, sample, "p", "movie", 860, 1000, userstore.ProgressThresholds{WatchedPct: threshold}, userstore.VersionHints{})
		if err != nil {
			t.Fatal(err)
		}
	}
	write(90)
	write(85)
	if got, err := store.GetProgress(ctx, "p", "movie"); err != nil || got == nil || !got.Completed || got.PositionSeconds != 0 {
		t.Fatalf("reclassified heartbeat = %+v, %v", got, err)
	}
}

// Progress saved before resume_at_ns existed is ordered by updated_at, which
// can be ahead of the clock. Adding the column orders such a row at the
// upgrade, so the next sample applies instead of waiting for that date. An
// upgrade interrupted before that ordering commits is redone on next open.
func TestUpgradeOrdersFutureDatedProgressAtTheUpgrade(t *testing.T) {
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	// watch_progress as it was before the ordering columns.
	if _, err := db.Exec(`
		CREATE TABLE watch_progress (
			profile_id TEXT NOT NULL, media_item_id TEXT NOT NULL,
			position_seconds REAL NOT NULL, duration_seconds REAL NOT NULL,
			completed BOOLEAN DEFAULT false, updated_at TEXT NOT NULL, event_at TEXT, synced_seq INTEGER,
			last_file_id INTEGER, last_resolution TEXT, last_hdr BOOLEAN, last_codec_video TEXT, last_edition_key TEXT,
			PRIMARY KEY (profile_id, media_item_id));
		INSERT INTO watch_progress (profile_id, media_item_id, position_seconds, duration_seconds, completed, updated_at)
		VALUES ('p', 'movie', 900, 3600, 0, ?)`, time.Now().UTC().Add(time.Hour).Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TRIGGER interrupt_upgrade BEFORE UPDATE ON watch_progress BEGIN SELECT RAISE(ABORT, 'interrupted'); END`); err != nil {
		t.Fatal(err)
	}
	if err := InitSchema(db); err == nil {
		t.Fatal("upgrade with its row writes failing succeeded")
	}
	if _, err := db.Exec(`DROP TRIGGER interrupt_upgrade`); err != nil {
		t.Fatal(err)
	}
	if err := InitSchema(db); err != nil {
		t.Fatal(err)
	}
	store := NewSQLiteUserStore(db)
	sample := userstore.PlaybackSample{SessionID: "session", Sequence: 1, AcceptedAt: time.Now().UTC()}
	written, _, err := store.WriteSequencedPlaybackProgress(t.Context(), sample, "p", "movie", 300, 3600, userstore.ProgressThresholds{}, userstore.VersionHints{})
	if err != nil || !written {
		t.Fatalf("seek after the upgrade over a future-dated row: written=%t, %v", written, err)
	}
}
