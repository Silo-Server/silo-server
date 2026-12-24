package userdb

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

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
