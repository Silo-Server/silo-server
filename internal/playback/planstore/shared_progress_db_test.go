package planstore

import (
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
