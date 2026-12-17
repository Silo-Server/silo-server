package planstore

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Silo-Server/silo-server/internal/playback"
)

// TestExpireStalledDB pins the check that decides, for every server, whether a
// play without media ends: it judges the play by the latest media any of them
// saved and stops the attempt in the same step. Media inside the limit and its
// margin, an unknown time, and a last accepted report that was a pause (the
// paused timeout's to end) keep the play. A resume gets time
// for new media or moving reports.
func TestExpireStalledDB(t *testing.T) {
	const grace, margin = playback.NoProgressSessionGrace, playback.SharedProgressMargin
	const over = grace + margin + time.Minute
	for name, tc := range map[string]struct {
		state            string
		progress         time.Duration // age of the last media; zero is unknown
		noRow, noAttempt bool
		resumeAge        time.Duration
		pausedReport     bool // the attempt's last accepted sample is a pause
		want             bool
	}{
		"no media, just resumed":         {state: "playing", progress: over, resumeAge: time.Second},
		"buffered HLS tail after resume": {state: "playing", progress: over, resumeAge: 90 * time.Second},
		"no media after resume grace":    {state: "playing", progress: over, want: true},
		"confirmed pause before report":  {state: "paused", progress: over},
		"no media, paused":               {state: "paused", progress: over, pausedReport: true},
		"inside the margin":              {state: "playing", progress: grace + margin/2},
		"media from another server":      {state: "playing", progress: time.Minute},
		"progress unknown":               {state: "playing"},
		"no lifecycle row":               {noRow: true},
		"no attempt, no media":           {state: "playing", progress: over, noAttempt: true, want: true},
		"no attempt, already stopped":    {state: "stopped", noAttempt: true, want: true},
		"no attempt, some media":         {state: "playing", progress: time.Minute, noAttempt: true},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, pool, store, session := newLifecycleAttemptDB(t)
			if _, err := store.ApplyProgress(ctx, session, playback.ProgressSampleV3{Sequence: 1, Position: 42, IsPaused: tc.pausedReport}); err != nil {
				t.Fatal(err)
			}
			transitionAge := over
			if tc.resumeAge > 0 {
				transitionAge = tc.resumeAge
			}
			if _, err := pool.Exec(ctx, `UPDATE playback_session_lifecycle SET state = COALESCE(NULLIF($2, ''), state),
				end_reason = CASE WHEN $2 = 'stopped' THEN 'stopped' END,
				activity_at = CASE WHEN $3::float8 > 0 THEN NOW() - make_interval(secs => $3) END,
				updated_at = NOW() - make_interval(secs => $4) WHERE session_id = $1`,
				session, tc.state, tc.progress.Seconds(), transitionAge.Seconds()); err != nil {
				t.Fatal(err)
			}
			if tc.noRow {
				if _, err := pool.Exec(ctx, `DELETE FROM playback_session_lifecycle WHERE session_id = $1`, session); err != nil {
					t.Fatal(err)
				}
			}
			if tc.noAttempt {
				if _, err := pool.Exec(ctx, `DELETE FROM playback_v3_attempts WHERE session_id = $1`, session); err != nil {
					t.Fatal(err)
				}
			}
			ids, err := store.StalledCandidates(ctx, []string{session})
			if err != nil || (len(ids) == 1) != tc.want {
				t.Fatalf("stalled candidates = %v, %v; want selected %v", ids, err, tc.want)
			}
			stopID := uuid.NewString()
			got, err := store.ExpireStalled(ctx, session, stopID)
			if err != nil || got != tc.want {
				t.Fatalf("ended = %v, %v; want %v", got, err, tc.want)
			}
			if tc.noAttempt {
				return
			}
			var stoppedBy *string
			if err := pool.QueryRow(ctx, `SELECT stop_id::text FROM playback_v3_attempts WHERE session_id = $1`, session).Scan(&stoppedBy); err != nil {
				t.Fatal(err)
			}
			if ended := stoppedBy != nil && *stoppedBy == stopID; ended != tc.want {
				t.Fatalf("attempt stopped by %v, want ended=%v", stoppedBy, tc.want)
			}
			if !tc.want {
				return
			}
			// A second server with a stale copy learns that the play is over.
			if again, err := store.ExpireStalled(ctx, session, uuid.NewString()); err != nil || !again {
				t.Fatalf("second server: ended = %v, %v; want it already ended", again, err)
			}
		})
	}
}

// TestReportsAreNotSharedProgressDB pins that no report a server accepts, not
// even a new position or a resume, counts as a play's media, and that saved
// media does. Saved progress never moves back, and a stopped session's is
// unknown.
func TestReportsAreNotSharedProgressDB(t *testing.T) {
	ctx, pool, store, session := newLifecycleAttemptDB(t)
	fresh := func() bool {
		t.Helper()
		ages, err := store.ProgressAges(ctx, []string{session})
		age, ok := ages[session]
		if err != nil || !ok {
			t.Fatalf("progress age = %v, %v, %v", age, ok, err)
		}
		return age < 30*time.Minute
	}
	if ages, err := store.ProgressAges(ctx, []string{session}); err != nil || len(ages) != 0 {
		t.Fatalf("a row without saved progress = %v, %v; want it unknown", ages, err)
	}
	if _, err := pool.Exec(ctx, `UPDATE playback_session_lifecycle SET activity_at = NOW() - interval '1 hour' WHERE session_id = $1`, session); err != nil {
		t.Fatal(err)
	}
	for i, sample := range []playback.ProgressSampleV3{{Position: 42}, {Position: 43, IsPaused: true}, {Position: 43}} {
		sample.Sequence = int64(i + 1)
		if _, err := store.ApplyProgress(ctx, session, sample); err != nil {
			t.Fatal(err)
		}
		if fresh() {
			t.Fatalf("report %+v counted as media", sample)
		}
	}

	save := func(age time.Duration) {
		t.Helper()
		if _, err := store.SaveProgress(ctx, map[string]time.Duration{session: age, "not-a-uuid": 0, uuid.NewString(): 0}); err != nil {
			t.Fatal(err)
		}
	}
	// The resume margin must have passed so the row lock alone keeps it.
	if _, err := pool.Exec(ctx, `UPDATE playback_session_lifecycle SET updated_at=NOW()-interval '5 minutes' WHERE session_id=$1`, session); err != nil {
		t.Fatal(err)
	}
	writer, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = writer.Rollback(ctx) }()
	if _, err := writer.Exec(ctx, `UPDATE playback_session_lifecycle SET activity_at=NOW() WHERE session_id=$1`, session); err != nil {
		t.Fatal(err)
	}
	if ended, err := store.ExpireStalled(ctx, session, uuid.NewString()); err != nil || ended {
		t.Fatalf("expiry during save = %v, %v", ended, err)
	}
	if err := writer.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	save(time.Minute)
	if !fresh() {
		t.Fatal("saved progress was not recorded")
	}
	save(2 * time.Hour)
	if !fresh() {
		t.Fatal("older progress replaced later progress")
	}
	// A stopped row saves no more, so its time says nothing about a play
	// rebuilt under its ID.
	if _, err := pool.Exec(ctx, `UPDATE playback_session_lifecycle SET state = 'stopped', end_reason = 'stopped' WHERE session_id = $1`, session); err != nil {
		t.Fatal(err)
	}
	if ages, err := store.ProgressAges(ctx, []string{session}); err != nil || len(ages) != 0 {
		t.Fatalf("a stopped session's progress = %v, %v; want it unknown", ages, err)
	}
}

func TestProgressSaveSkipsBusyPlayDB(t *testing.T) {
	ctx, pool, store, busy := newLifecycleAttemptDB(t)
	_, _, _, playing := newLifecycleAttemptDB(t)
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `UPDATE playback_session_lifecycle SET watch='{}' WHERE session_id=$1`, busy); err != nil {
		t.Fatal(err)
	}
	limited, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	saved, err := store.SaveProgress(limited, map[string]time.Duration{busy: 0, playing: 0})
	if err != nil {
		t.Fatalf("busy row blocked a different play: %v", err)
	}
	if _, err := tx.Exec(ctx, `SELECT 1 FROM playback_v3_attempts WHERE session_id=$1 FOR UPDATE`, busy); err != nil {
		t.Fatal(err)
	}
	if ended, err := store.ExpireStalled(limited, busy, uuid.NewString()); err != nil || ended {
		t.Fatalf("busy attempt should defer only its own expiry: ended=%v err=%v", ended, err)
	}
	if saved[busy] || !saved[playing] {
		t.Fatalf("wrong progress acknowledgements: %v", saved)
	}
	ages, err := store.ProgressAges(ctx, []string{busy, playing, "invalid"})
	if _, ok := ages[playing]; err != nil || !ok {
		t.Fatalf("other play lost its progress: known=%v err=%v", ok, err)
	}
}

func TestStalledAudiobookshelfPlayClosesDB(t *testing.T) {
	ctx, pool, store, session := newLifecycleAttemptDB(t)
	if _, err := pool.Exec(ctx, `DELETE FROM playback_v3_attempts WHERE session_id=$1`, session); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE playback_session_lifecycle SET frontend='abs', activity_at=now()-interval '1 hour' WHERE session_id=$1`, session); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO media_items(content_id,type,title) VALUES($1,'audiobook','Book')`, session); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id=$1`, session) })
	if _, err := pool.Exec(ctx, `INSERT INTO abs_playback_sessions(id,user_id,profile_id,content_id,media_file_id,play_method)
		SELECT session_id::text,user_id,profile_id,session_id::text,media_file_id,2
		FROM playback_session_lifecycle WHERE session_id=$1`, session); err != nil {
		t.Fatal(err)
	}
	if ended, err := store.ExpireStalled(ctx, session, uuid.NewString()); err != nil || !ended {
		t.Fatalf("ended=%v err=%v", ended, err)
	}
	var closed bool
	if err := pool.QueryRow(ctx, `SELECT closed_at IS NOT NULL FROM abs_playback_sessions WHERE id=$1`, session).Scan(&closed); err != nil || !closed {
		t.Fatalf("stalled book is still available for another segment: closed=%v err=%v", closed, err)
	}
}
