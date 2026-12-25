package planstore

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/playback/remotehistory"
	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

func TestRemoteHistoryOwnershipDB(t *testing.T) {
	ctx, pool, plans, first := newLifecycleAttemptDB(t)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	record, err := plans.GetAttempt(ctx, first)
	must(err)
	user, profile := record.UserID, record.ProfileID
	_, err = pool.Exec(ctx, "INSERT INTO playback_remote_profiles(user_id,profile_id) VALUES ($1,$2)", user, profile)
	must(err)
	sync := func(outputs []remotehistory.Output, starts ...remotehistory.Start) {
		t.Helper()
		must(pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error { return remotehistory.Sync(ctx, tx, user, profile, outputs, starts) }))
	}
	role := func(session string) remotehistory.Policy {
		t.Helper()
		p, err := NewPostgres(pool).RemoteHistory(ctx, user, profile, session)
		must(err)
		return p
	}
	reserve := func(src string, outputs []remotehistory.Output) string {
		t.Helper()
		session, id := uuid.NewString(), uuid.NewString()
		sync(outputs, remotehistory.Start{SourceSessionID: src, AttemptID: id})
		must(plans.SaveAttempt(ctx, playback.AttemptRecordV3{PlaybackAttemptID: id, SessionID: session, UserID: user, ProfileID: profile, RequestedMediaFileID: record.RequestedMediaFileID, EffectiveMediaFileID: record.EffectiveMediaFileID, CurrentPlanID: "playing", ExpiresAt: time.Now().Add(time.Hour)}))
		if role(session).Writer {
			t.Fatal("target can write before confirmation")
		}
		return session
	}
	lead := remotehistory.Output{SessionID: first, Writer: true}
	second := reserve(first, []remotehistory.Output{lead})
	follower := remotehistory.Output{SessionID: second}
	sync([]remotehistory.Output{lead, follower})
	if owner := role(first); !owner.Writer || !owner.Checkpoint || owner.ViewingID != first || role(second).Writer {
		t.Fatalf("unexpected group ownership %+v", owner)
	}
	stale, err := plans.ApplyProgress(ctx, second, playback.ProgressSampleV3{Sequence: 1, Position: 5})
	must(err)
	// A live follower missed its roster lease. Its next report is solo,
	// even though it shares the viewing with the original writer.
	sync([]remotehistory.Output{lead})
	if role(first).Checkpoint {
		t.Error("missing follower prevented the final history entry")
	}
	follower.Writer = true
	sync([]remotehistory.Output{follower, lead})
	if !role(first).Writer || role(second).Writer {
		t.Fatal("rejoining follower displaced the active writer or created two writers")
	}
	sync([]remotehistory.Output{follower})
	if role(first).Writer || !role(second).Writer || role(second).Accepts(stale.AcceptedAt) {
		t.Error("leader change did not fence old samples")
	}
	// Either player may be the only one that returns from a partition.
	sync([]remotehistory.Output{lead})
	if !role(first).Writer || role(second).Writer {
		t.Error("returning leader was permanently retired")
	}
	sync([]remotehistory.Output{follower})
	follower.Yielding = true
	sync([]remotehistory.Output{follower})
	if !role(second).Checkpoint {
		t.Error("yield would end the viewing")
	}
	third := reserve(second, nil)
	// The start command timed out before a playing target reported its session.
	sync(nil)
	sync([]remotehistory.Output{{SessionID: third, Writer: true}})
	final := role(third)
	if final.ViewingID != first || !final.Writer || final.Checkpoint || role(second).Writer {
		t.Fatalf("transfer split the viewing %+v", final)
	}
	// A stale heartbeat on another replica must not reattach a retired writer.
	sync([]remotehistory.Output{lead, {SessionID: third, Writer: true}})
	if role(first).Writer {
		t.Fatal("retired writer revived")
	}

	// Stop everywhere may fail on one of the screens. Keep the viewing
	// open until the last participant actually stops.
	last := remotehistory.Output{SessionID: third, Writer: true}
	fourth := reserve(third, []remotehistory.Output{last})
	follow := remotehistory.Output{SessionID: fourth}
	sync([]remotehistory.Output{last, follow})
	last.Finishing = true
	sync([]remotehistory.Output{last, follow})
	if !role(third).Checkpoint {
		t.Fatal("stop all closed the viewing before the follower stopped")
	}
	_, _, err = plans.StopAttempt(ctx, third, uuid.NewString(), nil)
	must(err)
	follow.Finishing, follow.Writer = true, true
	sync([]remotehistory.Output{follow})
	if role(fourth).Writer {
		t.Fatal("a follower became a second writer while stopping all")
	}
}

func TestRemoteCheckpointUsesWinningStopDB(t *testing.T) {
	ctx, pool, plans, session := newLifecycleAttemptDB(t)
	attempt, err := plans.GetAttempt(ctx, session)
	if err != nil {
		t.Fatal(err)
	}
	store, err := pgstore.NewPostgresProvider(pool).ForUser(ctx, attempt.UserID)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.CreateProfile(ctx, userstore.Profile{ID: attempt.ProfileID, Name: "Viewer"}); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, "INSERT INTO playback_remote_profiles(user_id,profile_id) VALUES ($1,$2)", attempt.UserID, attempt.ProfileID); err != nil {
		t.Fatal(err)
	}
	sync := func(outputs ...remotehistory.Output) {
		t.Helper()
		if err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
			return remotehistory.Sync(ctx, tx, attempt.UserID, attempt.ProfileID, outputs, nil)
		}); err != nil {
			t.Fatal(err)
		}
	}
	sync(remotehistory.Output{SessionID: session, Writer: true, Yielding: true})
	stopID := uuid.NewString()
	receipt, _, err := plans.StopAttempt(ctx, session, stopID, &playback.ProgressSampleV3{Sequence: 1, Position: 600})
	if err != nil {
		t.Fatal(err)
	}
	// Another replica acknowledged the yield while the finalizer was delayed.
	sync()
	if _, err := pool.Exec(ctx, "UPDATE playback_v3_attempts SET expires_at=NOW() WHERE session_id=$1", session); err != nil {
		t.Fatal(err)
	}
	owner, err := plans.RemoteHistory(ctx, attempt.UserID, attempt.ProfileID, session)
	if err != nil || owner.Accepts(receipt.AcceptedSampleAt) ||
		!owner.AcceptsStop(receipt.AcceptedSampleAt, stopID) ||
		owner.AcceptsStop(receipt.AcceptedSampleAt, uuid.NewString()) {
		t.Fatalf("yielded source must retain only the winning checkpoint: %+v, %v", owner, err)
	}
	write := func(id string, want bool) {
		t.Helper()
		sample := userstore.PlaybackSample{SessionID: session, Sequence: 1, AcceptedAt: receipt.AcceptedSampleAt, StopID: id}
		wrote, _, err := userstore.WritePlaybackProgress(ctx, store, sample, attempt.ProfileID, "movie", 600, 3600, userstore.ProgressThresholds{}, userstore.VersionHints{})
		if wrote != want || err != nil && (want || !errors.Is(err, userstore.ErrPlaybackSampleNotLatest)) {
			t.Fatalf("checkpoint wrote=%t err=%v want=%t", wrote, err, want)
		}
	}
	write("", false)
	write(uuid.NewString(), false)
	write(stopID, true)
	if err := store.SetProgress(ctx, attempt.ProfileID, "movie", 420, 3600, userstore.ProgressThresholds{}); err != nil {
		t.Fatal(err)
	}
	write(stopID, false)
}

func TestRemoteHistorySurvivesStopCleanupDB(t *testing.T) {
	ctx, pool, plans, session := newLifecycleAttemptDB(t)
	attempt, err := plans.GetAttempt(ctx, session)
	if err != nil {
		t.Fatal(err)
	}
	viewing := uuid.NewString()
	if _, err := pool.Exec(ctx, `
		WITH profile AS (
			INSERT INTO playback_remote_profiles(user_id,profile_id) VALUES ($1,$2) RETURNING user_id,profile_id
		)
		INSERT INTO playback_remote_history(user_id,profile_id,playback_attempt_id,viewing_id,role)
		SELECT user_id,profile_id,$3,$4,'follower' FROM profile`,
		attempt.UserID, attempt.ProfileID, attempt.PlaybackAttemptID, viewing); err != nil {
		t.Fatal(err)
	}
	receipt, _, err := plans.StopAttempt(ctx, session, uuid.NewString(), &playback.ProgressSampleV3{Sequence: 1, Position: 600})
	if err != nil {
		t.Fatal(err)
	}
	// Expiry never grants a follower an independent history, even between
	// accepting the stop and acquiring the lease to run its writers.
	if _, err := pool.Exec(ctx, "UPDATE playback_v3_attempts SET expires_at=NOW() WHERE session_id=$1", session); err != nil {
		t.Fatal(err)
	}
	sweep := func() {
		t.Helper()
		if _, err := plans.CleanupExpired(ctx, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	check := func(stage string) {
		t.Helper()
		sweep()
		p, err := plans.RemoteHistory(ctx, attempt.UserID, attempt.ProfileID, session)
		if err != nil || p.Writer || p.ViewingID != viewing || p.StopID != receipt.StopID {
			t.Fatalf("%s: follower lost its stop identity: %+v, %v", stage, p, err)
		}
	}
	claim := func(want bool) {
		t.Helper()
		if won, err := plans.ClaimStopFinalization(ctx, session, time.Now().Add(time.Minute)); err != nil || won != want {
			t.Fatalf("claim won=%t err=%v, want won=%t", won, err, want)
		}
	}
	replay := func() playback.StopReceiptV3 {
		t.Helper()
		got, first, err := plans.StopAttempt(ctx, session, receipt.StopID, nil)
		if err != nil || first {
			t.Fatalf("replay first=%t err=%v", first, err)
		}
		return got
	}
	check("before claim")
	claim(true)
	if _, err := pool.Exec(ctx, "UPDATE playback_v3_attempts SET stopped_at=NOW()-interval '1 hour' WHERE session_id=$1", session); err != nil {
		t.Fatal(err)
	}
	check("during finalization")
	claim(false)
	if got := replay(); got.FinalizingUntil.IsZero() {
		t.Errorf("could not replay the retained lease: %+v", got)
	}
	if err := plans.SaveAttempt(ctx, *attempt); !errors.Is(err, playback.ErrPlaybackAttemptExistsV3) {
		t.Fatalf("expired attempt reused during finalization: %v", err)
	}
	// The first replica died. A waiting replica must be able to read the
	// lapsed lease and take it over even if cleanup runs between the two.
	lapsed := time.Now().Add(-time.Second).Truncate(time.Microsecond)
	if _, err := pool.Exec(ctx, `UPDATE playback_v3_attempts
		SET stop_receipt=jsonb_set(stop_receipt, '{finalizing_until}', to_jsonb($2::timestamptz))
		WHERE session_id=$1`, session, lapsed); err != nil {
		t.Fatal(err)
	}
	if got := replay(); !got.FinalizingUntil.Equal(lapsed) {
		t.Errorf("waiter could not read the lapsed lease: %+v", got)
	}
	sweep()
	claim(true)
	receipt.Finalized = true
	receipt.HistoryID = uuid.NewString()
	if err := plans.RecordStopReceipt(ctx, session, receipt); err != nil {
		t.Fatal(err)
	}
	claim(false)
	if got := replay(); !got.Finalized || got.HistoryID != receipt.HistoryID {
		t.Errorf("waiter missed the committed history: %+v", got)
	}
	if _, _, err := plans.StopAttempt(ctx, session, uuid.NewString(), nil); !errors.Is(err, playback.ErrSessionNotFound) {
		t.Errorf("replayed an unrelated stop after expiry: %v", err)
	}
	sweep()
	var exists bool
	if err := pool.QueryRow(ctx, "SELECT EXISTS(SELECT FROM playback_v3_attempts WHERE session_id=$1)", session).Scan(&exists); err != nil || exists {
		t.Fatalf("finalized attempt remained after cleanup: %t, %v", exists, err)
	}
}

func TestRemoteExpiredFollowerCanRejoinDB(t *testing.T) {
	ctx, pool, plans, leader := newLifecycleAttemptDB(t)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	rec, err := plans.GetAttempt(ctx, leader)
	must(err)
	_, err = pool.Exec(ctx, "INSERT INTO playback_remote_profiles(user_id,profile_id) VALUES($1,$2)", rec.UserID, rec.ProfileID)
	must(err)
	rec.PlaybackAttemptID, rec.SessionID = uuid.NewString(), uuid.NewString()
	sync := func(outputs []remotehistory.Output, starts ...remotehistory.Start) {
		t.Helper()
		must(pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error { return remotehistory.Sync(ctx, tx, rec.UserID, rec.ProfileID, outputs, starts) }))
	}
	writer := remotehistory.Output{SessionID: leader, Writer: true}
	sync([]remotehistory.Output{writer}, remotehistory.Start{SourceSessionID: leader, AttemptID: rec.PlaybackAttemptID})
	must(plans.SaveAttempt(ctx, *rec))
	sync([]remotehistory.Output{writer, {SessionID: rec.SessionID}})
	_, err = pool.Exec(ctx, "UPDATE playback_v3_attempts SET expires_at=now() WHERE session_id=$1", rec.SessionID)
	must(err)
	sync([]remotehistory.Output{writer})
	rec.SessionID = uuid.NewString()
	must(plans.SaveAttempt(ctx, *rec))
	sync([]remotehistory.Output{{SessionID: rec.SessionID, Writer: true}})
	got, err := plans.RemoteHistory(ctx, rec.UserID, rec.ProfileID, rec.SessionID)
	must(err)
	if !got.Writer || got.ViewingID != leader {
		t.Fatalf("rejoined player lost ownership: %+v", got)
	}
}

// The session looked up who saves before another screen took over. The write
// itself must still refuse, for a resume point and for a finished title.
// Two paused screens: the one that saves leaves, and the other takes over. Its
// next report repeats its position, but is the first one it saves by. Dated by
// when the film last moved, it would lose the viewing its history entry.
func TestAPausedScreenThatTakesOverCanSaveDB(t *testing.T) {
	ctx, pool, plans, session := newLifecycleAttemptDB(t)
	attempt, err := plans.GetAttempt(ctx, session)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, "INSERT INTO playback_remote_profiles(user_id,profile_id) VALUES ($1,$2)", attempt.UserID, attempt.ProfileID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO playback_remote_history (user_id,profile_id,playback_attempt_id,viewing_id,role)
		VALUES ($1,$2,$3,$4,'follower')`, attempt.UserID, attempt.ProfileID, attempt.PlaybackAttemptID, session); err != nil {
		t.Fatal(err)
	}
	paused := func(sequence int64) time.Time {
		t.Helper()
		receipt, err := plans.ApplyProgress(ctx, session, playback.ProgressSampleV3{Sequence: sequence, Position: 600, IsPaused: true})
		if err != nil {
			t.Fatal(err)
		}
		return receipt.AcceptedAt
	}
	if first := paused(1); !paused(2).Equal(first) {
		t.Fatal("a repeated pause counts as playing")
	}
	if _, err := pool.Exec(ctx, "UPDATE playback_remote_history SET role='writer', writer_since=clock_timestamp() WHERE playback_attempt_id=$1", attempt.PlaybackAttemptID); err != nil {
		t.Fatal(err)
	}
	taken := paused(3)
	policy, err := plans.RemoteHistory(ctx, attempt.UserID, attempt.ProfileID, session)
	if err != nil || !policy.Accepts(taken) {
		t.Fatalf("a paused screen can never save: %+v, sample of %v, err %v", policy, taken, err)
	}
	if !paused(4).Equal(taken) {
		t.Fatal("only the first report after taking over is new")
	}
}

func TestOnlyTheRemoteWriterSavesProgressDB(t *testing.T) {
	for name, position := range map[string]float64{"resume point": 600, "finished": 3590} {
		t.Run(name, func(t *testing.T) {
			ctx, pool, plans, session := newLifecycleAttemptDB(t)
			attempt, err := plans.GetAttempt(ctx, session)
			if err != nil {
				t.Fatal(err)
			}
			store, err := pgstore.NewPostgresProvider(pool).ForUser(ctx, attempt.UserID)
			if err != nil {
				t.Fatal(err)
			}
			if err := store.CreateProfile(ctx, userstore.Profile{ID: attempt.ProfileID, Name: "Viewer"}); err != nil {
				t.Fatal(err)
			}
			if _, err := pool.Exec(ctx, "INSERT INTO playback_remote_profiles(user_id,profile_id) VALUES ($1,$2)", attempt.UserID, attempt.ProfileID); err != nil {
				t.Fatal(err)
			}
			if _, err := pool.Exec(ctx, `INSERT INTO playback_remote_history (user_id,profile_id,playback_attempt_id,viewing_id,role)
				VALUES ($1,$2,$3,$4,'follower')`, attempt.UserID, attempt.ProfileID, attempt.PlaybackAttemptID, session); err != nil {
				t.Fatal(err)
			}
			receipt, err := plans.ApplyProgress(ctx, session, playback.ProgressSampleV3{Sequence: 1, Position: position})
			if err != nil {
				t.Fatal(err)
			}
			write := func(role string, since time.Time, want bool) {
				t.Helper()
				if _, err := pool.Exec(ctx, "UPDATE playback_remote_history SET role=$2, writer_since=$3 WHERE playback_attempt_id=$1",
					attempt.PlaybackAttemptID, role, since); err != nil {
					t.Fatal(err)
				}
				sample := userstore.PlaybackSample{SessionID: session, Sequence: 1, AcceptedAt: receipt.AcceptedAt}
				wrote, _, err := userstore.WritePlaybackProgress(ctx, store, sample, attempt.ProfileID, "movie", position, 3600, userstore.ProgressThresholds{}, userstore.VersionHints{})
				if wrote != want || err != nil && (want || !errors.Is(err, userstore.ErrPlaybackSampleNotLatest)) {
					t.Fatalf("%s wrote=%t err=%v want=%t", role, wrote, err, want)
				}
			}
			write("follower", receipt.AcceptedAt.Add(-time.Minute), false)
			write("writer", receipt.AcceptedAt.Add(time.Minute), false)
			write("writer", receipt.AcceptedAt.Add(-time.Minute), true)
		})
	}
}
