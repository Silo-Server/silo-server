package pgstore

import (
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

// A provider-ID merge from an older source assigns updated_at its own value
// and keeps the destination's position. That must keep the play's sample, so
// its expiry can still clear its own position when the watched threshold
// drops before it is recovered.
func TestPostgresMergeKeepsANewerSample(t *testing.T) {
	pool := testPool(t)
	userID := seedTestUser(t, pool, "merge-sample")
	store := newStore(pool, userID)
	ctx := t.Context()
	if err := store.CreateProfile(ctx, userstore.Profile{ID: "p1", Name: "Viewer"}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	sample := userstore.PlaybackSample{SessionID: uuid.NewString(), Sequence: 1, AcceptedAt: now.Add(-time.Minute)}
	expire := func(watchedPct int) {
		t.Helper()
		_, _, err := userstore.CommitPlaybackStop(ctx, store, userstore.PlaybackStopWrite{
			Entry: userstore.WatchHistoryEntry{ID: uuid.NewString(), ProfileID: "p1", MediaItemID: "movie",
				WatchedAt: now.Format(time.RFC3339), DurationSeconds: 1000, Source: userstore.WatchHistorySourcePlayback},
			ReplayUntil:     now.Add(time.Hour),
			PositionSeconds: 860,
			Thresholds:      userstore.ProgressThresholds{WatchedPct: watchedPct},
			Expiry:          &sample,
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	expire(90)
	// The merge's conflict update, with the destination newer than the source.
	if _, err := pool.Exec(ctx, `
		UPDATE user_watch_progress SET updated_at = GREATEST(updated_at, $2::timestamptz)
		WHERE user_id = $1 AND profile_id = 'p1' AND media_item_id = 'movie'`, userID, now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	expire(85)
	if got, err := store.GetProgress(ctx, "p1", "movie"); err != nil || got == nil || !got.Completed || got.PositionSeconds != 0 {
		t.Fatalf("expiry completed under a lower threshold after a merge = %+v, %v; want watched at 0", got, err)
	}
}

// During a rolling upgrade an older server writes the row without the position
// inside the file. These are the statements it runs. Each must drop the old
// value, or the next resume would combine one play's file with another's point.
func TestPostgresOlderServerReplacesFilePosition(t *testing.T) {
	pool := testPool(t)
	userID := seedTestUser(t, pool, "older-server-file-position")
	store := newStore(pool, userID)
	ctx := t.Context()
	if err := store.CreateProfile(ctx, userstore.Profile{ID: "p1", Name: "Viewer"}); err != nil {
		t.Fatal(err)
	}
	inFile := 35.0
	for _, tc := range []struct {
		name, sql string
		args      []any
		keeps     bool
	}{
		{name: "heartbeat", sql: `INSERT INTO user_watch_progress (user_id, profile_id, media_item_id, position_seconds, duration_seconds, completed, updated_at, resume_at, resume_session_id)
			VALUES ($1, 'p1', $2, 50, 120, FALSE, now(), now(), 'older')
			ON CONFLICT(user_id, profile_id, media_item_id) DO UPDATE SET position_seconds = excluded.position_seconds,
				duration_seconds = excluded.duration_seconds, resume_at = excluded.resume_at, resume_session_id = excluded.resume_session_id,
				updated_at = excluded.updated_at, event_at = excluded.updated_at`},
		{name: "heartbeat with its file", sql: `INSERT INTO user_watch_progress (user_id, profile_id, media_item_id, position_seconds, duration_seconds, completed, updated_at, resume_at, resume_session_id, last_file_id)
			VALUES ($1, 'p1', $2, 50, 120, FALSE, now(), now(), 'older', 2)
			ON CONFLICT(user_id, profile_id, media_item_id) DO UPDATE SET position_seconds = excluded.position_seconds,
				duration_seconds = excluded.duration_seconds, resume_at = excluded.resume_at, resume_session_id = excluded.resume_session_id,
				updated_at = excluded.updated_at, event_at = excluded.updated_at, last_file_id = excluded.last_file_id`},
		{name: "same position in one file", sql: `UPDATE user_watch_progress SET duration_seconds = 7200, resume_at = clock_timestamp(), updated_at = now()
			WHERE user_id = $1 AND media_item_id = $2`},
		{name: "clear", sql: `UPDATE user_watch_progress SET position_seconds = 0, completed = FALSE, updated_at = now() WHERE user_id = $1 AND media_item_id = $2`},
		{name: "hints of another file", sql: `UPDATE user_watch_progress SET last_file_id = 9 WHERE user_id = $1 AND media_item_id = $2`},
		{name: "watched latch", sql: `UPDATE user_watch_progress SET completed = TRUE WHERE user_id = $1 AND media_item_id = $2`, keeps: true},
		{name: "hide from Continue Watching", sql: `UPDATE user_watch_progress SET hide_from_continue = TRUE WHERE user_id = $1 AND media_item_id = $2`, keeps: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			item := uuid.NewString()
			if _, _, err := userstore.CommitPlaybackStop(ctx, store, userstore.PlaybackStopWrite{
				Entry: userstore.WatchHistoryEntry{ID: uuid.NewString(), ProfileID: "p1", MediaItemID: item,
					WatchedAt: time.Now().UTC().Format(time.RFC3339), DurationSeconds: 240, Source: userstore.WatchHistorySourcePlayback},
				ReplayUntil: time.Now().Add(time.Hour), PositionSeconds: 155,
				Hints: userstore.VersionHints{FileID: 2, FilePositionSeconds: &inFile},
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := pool.Exec(ctx, tc.sql, userID, item); err != nil {
				t.Fatal(err)
			}
			got, err := store.GetProgress(ctx, "p1", item)
			if err != nil || got == nil {
				t.Fatalf("progress = %+v, %v", got, err)
			}
			if (got.FilePositionSeconds != nil) != tc.keeps {
				t.Fatalf("position inside the file = %v after an older server's write, want kept=%t", got.FilePositionSeconds, tc.keeps)
			}
		})
	}
}
