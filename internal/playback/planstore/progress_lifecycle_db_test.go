package planstore

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/notifications"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

// TestProgressCommitsLifecycleStateDB pins the ordering the lifecycle events
// rely on: an accepted progress sample commits the session's announced pause
// state with it, in the client's sequence order, so a sample that arrives
// late changes nothing, and a stopped lifecycle never moves. An idle expiry
// claims the attempt only while no progress landed since its cutoff.
func TestProgressCommitsLifecycleStateDB(t *testing.T) {
	ctx, pool, store, session := newLifecycleAttemptDB(t)
	state := func() (string, int64) {
		t.Helper()
		var s string
		var seq int64
		if err := pool.QueryRow(ctx, `SELECT state, seq FROM playback_session_lifecycle WHERE session_id = $1`, session).Scan(&s, &seq); err != nil {
			t.Fatal(err)
		}
		return s, seq
	}
	apply := func(sequence int64, paused bool) *playback.LifecycleChangeV3 {
		t.Helper()
		receipt, err := store.ApplyProgress(ctx, session, playback.ProgressSampleV3{Sequence: sequence, Position: float64(sequence * 10), IsPaused: paused})
		if err != nil {
			t.Fatal(err)
		}
		return receipt.Lifecycle
	}

	_, startSeq := state()
	paused := apply(1, true)
	if paused == nil || !paused.Paused || paused.Seq <= startSeq {
		t.Fatalf("pause = %+v, want a paused change after %d", paused, startSeq)
	}
	resumed := apply(3, false)
	if resumed == nil || resumed.Paused || resumed.Seq <= paused.Seq {
		t.Fatalf("resume = %+v, want a playing change after %d", resumed, paused.Seq)
	}
	if late := apply(2, true); late != nil {
		t.Fatalf("a sample older than the accepted one changed the state: %+v", late)
	}
	if same := apply(4, false); same != nil {
		t.Fatalf("a sample with the same state announced a change: %+v", same)
	}
	if got, seq := state(); got != "playing" || seq != resumed.Seq {
		t.Fatalf("lifecycle = %s at %d, want playing at %d", got, seq, resumed.Seq)
	}
	if _, err := pool.Exec(ctx, `UPDATE playback_session_lifecycle SET state = 'stopped', end_reason = 'stopped' WHERE session_id = $1`, session); err != nil {
		t.Fatal(err)
	}
	if after := apply(5, true); after != nil {
		t.Fatalf("a stopped lifecycle moved: %+v", after)
	}

	stopID := uuid.NewString()
	if expired, err := store.ExpireIdleAttempt(ctx, session, stopID, time.Now().Add(-time.Hour)); err != nil || expired {
		t.Fatalf("expire with fresh progress = %v, %v; want false", expired, err)
	}
	if expired, err := store.ExpireIdleAttempt(ctx, session, stopID, time.Now().Add(time.Minute)); err != nil || !expired {
		t.Fatalf("expire after the cutoff = %v, %v; want true", expired, err)
	}
	if expired, err := store.ExpireIdleAttempt(ctx, session, stopID, time.Now().Add(time.Minute)); err != nil || expired {
		t.Fatalf("second expire = %v, %v; want false", expired, err)
	}
	receipt, first, err := store.StopAttempt(ctx, session, uuid.NewString(), nil)
	if err != nil || first || receipt.StopID != stopID || receipt.Accepted == nil || receipt.Accepted.Sequence != 5 {
		t.Fatalf("stop after expiry = %+v first=%v err=%v; want the expiry's receipt at sequence 5", receipt, first, err)
	}
}

// A report accepted while an attempt played must not bring back a resume point
// the viewer cleared since, once the attempt has stopped, expired or moved on
// to a later report.
func TestLatePlaybackProgressCannotRestoreClearedResumeDB(t *testing.T) {
	for name, end := range map[string]func(context.Context, *pgxpool.Pool, *Postgres, string) error{
		"stopped": func(ctx context.Context, _ *pgxpool.Pool, attempts *Postgres, session string) error {
			_, _, err := attempts.StopAttempt(ctx, session, uuid.NewString(), nil)
			return err
		},
		"expired": func(ctx context.Context, pool *pgxpool.Pool, _ *Postgres, session string) error {
			_, err := pool.Exec(ctx, `UPDATE playback_v3_attempts SET expires_at = NOW() - INTERVAL '1 second' WHERE session_id = $1::uuid`, session)
			return err
		},
		"superseded": func(ctx context.Context, _ *pgxpool.Pool, attempts *Postgres, session string) error {
			_, err := attempts.ApplyProgress(ctx, session, playback.ProgressSampleV3{Sequence: 2, Position: 610})
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, pool, attempts, session := newLifecycleAttemptDB(t)
			attempt, err := attempts.GetAttempt(ctx, session)
			if err != nil {
				t.Fatal(err)
			}
			store, err := pgstore.NewPostgresProvider(pool).ForUser(ctx, attempt.UserID)
			if err != nil {
				t.Fatal(err)
			}
			accepted, err := attempts.ApplyProgress(ctx, session, playback.ProgressSampleV3{Sequence: 1, Position: 600})
			if err != nil {
				t.Fatal(err)
			}
			if err := end(ctx, pool, attempts, session); err != nil {
				t.Fatal(err)
			}
			const mediaID = "movie:cleared-resume"
			if err := store.ClearProgress(ctx, attempt.ProfileID, mediaID); err != nil {
				t.Fatal(err)
			}
			writer, ok := store.(userstore.SequencedPlaybackProgressWriter)
			if !ok {
				t.Fatal("the user store has no sequenced progress writer")
			}
			written, _, err := writer.WriteSequencedPlaybackProgress(ctx, userstore.PlaybackSample{SessionID: session, Sequence: 1, AcceptedAt: accepted.AcceptedAt},
				attempt.ProfileID, mediaID, 600, 3600, userstore.ProgressThresholds{}, userstore.VersionHints{})
			if !errors.Is(err, userstore.ErrPlaybackSampleNotLatest) || written {
				t.Errorf("late report written = %t, %v, want it refused", written, err)
			}
			if saved, err := store.GetProgress(ctx, attempt.ProfileID, mediaID); err != nil || saved != nil {
				t.Errorf("resume point after the late report = %+v, %v, want none", saved, err)
			}
		})
	}
}

func TestLatePlaybackProgressCannotOverwriteFinalStopDB(t *testing.T) {
	ctx, pool, attempts, session := newLifecycleAttemptDB(t)
	attempt, err := attempts.GetAttempt(ctx, session)
	if err != nil {
		t.Fatal(err)
	}
	provider := notifications.WrapUserStoreProvider(pgstore.NewPostgresProvider(pool), &notifications.System{})
	store, err := provider.ForUser(ctx, attempt.UserID)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.CreateProfile(ctx, userstore.Profile{ID: attempt.ProfileID, Name: "Viewer"}); err != nil {
		t.Fatal(err)
	}
	writer, ok := store.(userstore.SequencedPlaybackProgressWriter)
	if !ok {
		t.Fatal("production user-store wrapper lost the sequenced progress writer")
	}
	const mediaID = "movie:stop-fence"
	const duration = 3600
	thresholds := userstore.ProgressThresholds{}
	hints := userstore.VersionHints{FileID: attempt.RequestedMediaFileID}
	assertPosition := func(want float64) {
		t.Helper()
		saved, err := store.GetProgress(ctx, attempt.ProfileID, mediaID)
		if err != nil || saved == nil || saved.PositionSeconds != want {
			t.Fatalf("saved progress = %+v, %v, want %v", saved, err, want)
		}
	}
	// A second device starts a rewatch before the first device's completion
	// reaches the user store. Keep both the completion and the new position.
	const other = "movie:delayed-completion"
	finished, err := attempts.ApplyProgress(ctx, session, playback.ProgressSampleV3{Sequence: 1, Position: 3500})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetProgress(ctx, attempt.ProfileID, other, 300, duration, thresholds); err != nil {
		t.Fatal(err)
	}
	sample := userstore.PlaybackSample{SessionID: session, Sequence: 1, AcceptedAt: finished.AcceptedAt}
	for _, wantCompletion := range []bool{true, false} {
		_, completed, err := writer.WriteSequencedPlaybackProgress(ctx, sample, attempt.ProfileID, other, 3500, duration, thresholds, hints)
		if err != nil || completed != wantCompletion {
			t.Fatalf("delayed completion = %t, %v, want %t", completed, err, wantCompletion)
		}
	}
	if saved, err := store.GetProgress(ctx, attempt.ProfileID, other); err != nil || saved == nil || !saved.Completed || saved.PositionSeconds != 300 || saved.LastFileID != nil {
		t.Fatalf("rewatch = %+v, %v", saved, err)
	}

	receipt, err := attempts.ApplyProgress(ctx, session, playback.ProgressSampleV3{Sequence: 2, Position: 600})
	if err != nil {
		t.Fatal(err)
	}
	writeHeartbeat := func(wantWritten bool, wantErr error) {
		t.Helper()
		written, _, err := writer.WriteSequencedPlaybackProgress(ctx, userstore.PlaybackSample{SessionID: session, Sequence: 2, AcceptedAt: receipt.AcceptedAt}, attempt.ProfileID, mediaID, 600, duration, thresholds, hints)
		if !errors.Is(err, wantErr) || written != wantWritten {
			t.Fatalf("heartbeat write = %v, %v, want %v, %v", written, err, wantWritten, wantErr)
		}
	}
	writeHeartbeat(true, nil)
	assertPosition(600)
	// The same sample now falls in the credits. A replay clears its own resume.
	thresholds.CreditsStartSeconds = 590
	writeHeartbeat(true, nil)
	assertPosition(0)
	thresholds.CreditsStartSeconds = 0

	// The attempt is still live, but a second device finished the item.
	// Retrying the same sample must not make it the latest write.
	if err := store.MarkWatched(ctx, attempt.ProfileID, mediaID, duration); err != nil {
		t.Fatal(err)
	}
	writeHeartbeat(false, nil)
	assertPosition(0)

	// Another replica wins the stop and stores its final position while
	// the first replica still has an accepted heartbeat to persist.
	final := playback.ProgressSampleV3{Sequence: 3, Position: 900}
	stopID := "c2c87108-1bb1-4d1b-b25d-c37d928a9bd7"
	if _, first, err := attempts.StopAttempt(ctx, session, stopID, &final); err != nil || !first {
		t.Fatalf("stop was not accepted: first=%v, %v", first, err)
	}
	if err := store.SetProgress(ctx, attempt.ProfileID, mediaID, final.Position, duration, thresholds); err != nil {
		t.Fatal(err)
	}
	writeHeartbeat(false, userstore.ErrPlaybackSampleNotLatest)
	assertPosition(900)
}

func TestPlaybackStopCommitsResumeAndEpisodeSpanOnceDB(t *testing.T) {
	ctx, pool, attempts, session := newLifecycleAttemptDB(t)
	attempt, err := attempts.GetAttempt(ctx, session)
	if err != nil {
		t.Fatal(err)
	}
	provider := notifications.WrapUserStoreProvider(pgstore.NewPostgresProvider(pool), &notifications.System{})
	store, err := provider.ForUser(ctx, attempt.UserID)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.CreateProfile(ctx, userstore.Profile{ID: attempt.ProfileID, Name: "Viewer"}); err != nil {
		t.Fatal(err)
	}

	const first = "episode:span-start"
	const second = "episode:span-end"
	history := userstore.WatchHistoryEntry{
		ID: uuid.NewString(), ProfileID: attempt.ProfileID, MediaItemID: first, DurationSeconds: 3600,
		Completed: true, Source: userstore.WatchHistorySourcePlayback,
	}
	spanHistory := history
	spanHistory.MediaItemID = second
	stop := userstore.PlaybackStopWrite{
		Entry: history, PositionSeconds: 3590, Hints: userstore.VersionHints{FileID: attempt.RequestedMediaFileID},
		ReplayUntil:    time.Now().Add(time.Hour),
		SpannedTargets: []userstore.MarkWatchedTarget{{MediaItemID: second}},
		SpannedHistory: []userstore.WatchHistoryEntry{spanHistory},
	}
	assertHistoryCount := func(want int) {
		t.Helper()
		var count int
		err := pool.QueryRow(ctx, "SELECT count(*) FROM user_watch_history WHERE user_id = $1", attempt.UserID).Scan(&count)
		if err != nil || count != want {
			t.Fatalf("history count = %d, %v, want %d", count, err, want)
		}
	}
	// The duplicate ID fails during the span's history insert, after both
	// progress writes. None of those writes may survive that failure.
	if _, _, err := userstore.CommitPlaybackStop(ctx, store, stop); err == nil {
		t.Fatal("expected span history insert to fail")
	}
	for _, id := range []string{first, second} {
		if saved, err := store.GetProgress(ctx, attempt.ProfileID, id); err != nil || saved != nil {
			t.Fatalf("failed stop left %s progress: %+v, %v", id, saved, err)
		}
	}
	assertHistoryCount(0)

	stop.SpannedHistory[0].ID = uuid.NewString()
	spanned, replay, err := userstore.CommitPlaybackStop(ctx, store, stop)
	if err != nil || replay || len(spanned) != 1 {
		t.Fatalf("retried stop changed %d span entries, replay=%v, err=%v", len(spanned), replay, err)
	}
	for _, id := range []string{first, second} {
		if saved, err := store.GetProgress(ctx, attempt.ProfileID, id); err != nil || saved == nil || !saved.Completed || saved.PositionSeconds != 0 {
			t.Fatalf("successful stop left %s progress: %+v, %v", id, saved, err)
		}
	}
	assertHistoryCount(2)

	// History removal can happen after commit and before the receipt is saved.
	// A replay must preserve the removal and the next play's resume point.
	if err := store.RemoveHistoryItems(ctx, attempt.ProfileID, []string{first}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := store.SetProgress(ctx, attempt.ProfileID, first, 600, 3600, stop.Thresholds); err != nil {
		t.Fatal(err)
	}
	if _, replay, err := userstore.CommitPlaybackStop(ctx, store, stop); err != nil || !replay {
		t.Fatalf("committed stop replay = %v, %v", replay, err)
	}
	if saved, err := store.GetProgress(ctx, attempt.ProfileID, first); err != nil || saved == nil || saved.PositionSeconds != 600 {
		t.Fatalf("stop replay changed newer resume point: %+v, %v", saved, err)
	}
	assertHistoryCount(1)
}

// TestProgressAcceptTimeFollowsTheLockHolderDB pins that a sample's accept
// time is taken after the attempt's lock is acquired. The previous sample's
// progress writer holds that lock through its resume-point write, and an
// expiry treats a resume point written after the accept time as newer than
// the sample (#6122).
func TestProgressAcceptTimeFollowsTheLockHolderDB(t *testing.T) {
	ctx, pool, store, session := newLifecycleAttemptDB(t)
	if _, err := store.ApplyProgress(ctx, session, playback.ProgressSampleV3{Sequence: 1, Position: 10}); err != nil {
		t.Fatal(err)
	}
	writer, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = writer.Rollback(ctx) }()
	if _, err := writer.Exec(ctx, `SELECT 1 FROM playback_v3_attempts WHERE session_id = $1::uuid FOR UPDATE`, session); err != nil {
		t.Fatal(err)
	}
	applied := make(chan error, 1)
	go func() {
		_, err := store.ApplyProgress(ctx, session, playback.ProgressSampleV3{Sequence: 2, Position: 20})
		applied <- err
	}()
	waitForLockWait(t, ctx, store, "%playback_v3_attempts%")
	var released time.Time
	if err := writer.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&released); err != nil {
		t.Fatal(err)
	}
	if err := writer.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-applied; err != nil {
		t.Fatal(err)
	}
	var accepted time.Time
	if err := pool.QueryRow(ctx, `SELECT (last_sample->>'accepted_at')::timestamptz FROM playback_v3_attempts WHERE session_id = $1::uuid`, session).Scan(&accepted); err != nil {
		t.Fatal(err)
	}
	if !accepted.After(released) {
		t.Fatalf("sample accepted at %v, before the lock holder released at %v", accepted, released)
	}
}

// TestReplayedProgressDoesNotWaitOnTheAttemptLockDB pins that a sample the
// attempt will not apply (a replay or an older sequence) answers without
// queueing behind the attempt's lock holder.
func TestReplayedProgressDoesNotWaitOnTheAttemptLockDB(t *testing.T) {
	ctx, pool, store, session := newLifecycleAttemptDB(t)
	if _, err := store.ApplyProgress(ctx, session, playback.ProgressSampleV3{Sequence: 2, Position: 20}); err != nil {
		t.Fatal(err)
	}
	holder, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Rollback(ctx) }()
	if _, err := holder.Exec(ctx, `SELECT 1 FROM playback_v3_attempts WHERE session_id = $1::uuid FOR UPDATE`, session); err != nil {
		t.Fatal(err)
	}
	for _, sample := range []playback.ProgressSampleV3{{Sequence: 2, Position: 20}, {Sequence: 1, Position: 10}} {
		callCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		receipt, err := store.ApplyProgress(callCtx, session, sample)
		cancel()
		if err != nil {
			t.Fatalf("sequence %d waited on the lock holder: %v", sample.Sequence, err)
		}
		if receipt.Outcome == playback.ProgressAppliedV3 {
			t.Fatalf("sequence %d applied twice", sample.Sequence)
		}
	}
}

// TestProgressSurvivesALifecycleChangeDB pins that a sample still applies when
// its session's lifecycle row changes while the sample waits for that row, and
// that it does not move a lifecycle the change stopped.
func TestProgressSurvivesALifecycleChangeDB(t *testing.T) {
	for name, tc := range map[string]struct {
		change string
		moved  bool
	}{
		"activity": {`SET activity_at = NOW()`, true},
		"stop":     {`SET state = 'stopped', end_reason = 'stopped'`, false},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, pool, store, session := newLifecycleAttemptDB(t)
			writer, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = writer.Rollback(ctx) }()
			if _, err := writer.Exec(ctx, `UPDATE playback_session_lifecycle `+tc.change+` WHERE session_id = $1`, session); err != nil {
				t.Fatal(err)
			}
			type result struct {
				receipt playback.ProgressReceiptV3
				err     error
			}
			done := make(chan result, 1)
			go func() {
				receipt, err := store.ApplyProgress(ctx, session, playback.ProgressSampleV3{Sequence: 1, Position: 10, IsPaused: true})
				done <- result{receipt, err}
			}()
			waitForLockWait(t, ctx, store, "%UPDATE playback_session_lifecycle%")
			if err := writer.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			got := <-done
			if got.err != nil || got.receipt.Outcome != playback.ProgressAppliedV3 || (got.receipt.Lifecycle != nil) != tc.moved {
				t.Fatalf("receipt = %+v, %v; want applied with a lifecycle change: %v", got.receipt, got.err, tc.moved)
			}
		})
	}
}

// TestProgressAttemptMatchesTheFullReadDB: a progress report decides
// ownership, the stop answer, Watch Party release and persistence from the
// short read, so every field it documents must equal the full read's.
func TestProgressAttemptMatchesTheFullReadDB(t *testing.T) {
	ctx, pool, store, session := newLifecycleAttemptDB(t)
	check := func(label string) {
		t.Helper()
		full, err := store.GetAttempt(ctx, session)
		if err != nil {
			t.Fatal(err)
		}
		got, err := store.GetProgressAttempt(ctx, session)
		if err != nil {
			t.Fatal(err)
		}
		want := &playback.AttemptRecordV3{
			PartyPreparationRevision: full.PartyPreparationRevision,
			PlaybackAttemptID:        full.PlaybackAttemptID, SessionID: full.SessionID, UserID: full.UserID, ProfileID: full.ProfileID,
			RequestedMediaFileID: full.RequestedMediaFileID, EffectiveMediaFileID: full.EffectiveMediaFileID,
			CurrentPlan: playback.PlanV3{Delivery: full.CurrentPlan.Delivery, Source: playback.SourceDescriptorV3{DurationSeconds: full.CurrentPlan.Source.DurationSeconds}},
			NormalizedRequest: playback.StartRequestV3{
				WatchPartyPreparation: full.NormalizedRequest.WatchPartyPreparation,
				ProgressPersistence:   full.NormalizedRequest.ProgressPersistence,
				ClientFeatures:        got.NormalizedRequest.ClientFeatures,
				MultipartStart:        full.NormalizedRequest.MultipartStart,
			},
			StoppedAt: full.StoppedAt, StopID: full.StopID, LoginSessionID: full.LoginSessionID,
		}
		if !reflect.DeepEqual(got, want) || !slices.Equal(got.NormalizedRequest.ClientFeatures, full.NormalizedRequest.ClientFeatures) {
			t.Fatalf("%s: progress read = %+v, want %+v", label, got, want)
		}
	}
	check("minimal")
	if _, err := pool.Exec(ctx, `UPDATE playback_v3_attempts SET login_session_id = 'login-1',
		current_plan = jsonb_set(current_plan, '{source,duration_seconds}', '1581.5'),
		normalized_request = normalized_request || '{"progress_persistence":"client","client_features":["paused_timeout_v1"],
			"watch_party_preparation":{"room_id":"room","transition_id":"move"},
			"multipart_start":{"part_index":2,"hold_until_seconds":155}}'
		WHERE session_id = $1::uuid`, session); err != nil {
		t.Fatal(err)
	}
	check("complete")
	if _, _, err := store.StopAttempt(ctx, session, uuid.NewString(), nil); err != nil {
		t.Fatal(err)
	}
	check("stopped")
	if _, err := store.GetProgressAttempt(ctx, uuid.NewString()); !errors.Is(err, playback.ErrSessionNotFound) {
		t.Fatalf("unknown session = %v, want ErrSessionNotFound", err)
	}
}

// newLifecycleAttemptDB saves a live attempt and a playing native lifecycle
// row for one session.
func newLifecycleAttemptDB(t *testing.T) (context.Context, *pgxpool.Pool, *Postgres, string) {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	unique := "lifecycle-progress-" + uuid.NewString()
	var folderID, userID, fileID int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders(type,name) VALUES('movies',$1) RETURNING id`, unique).Scan(&folderID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO users(username,role) VALUES($1,'user') RETURNING id`, unique).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, userID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = $1`, folderID)
	})
	if err := pool.QueryRow(ctx, `INSERT INTO media_files(media_folder_id,file_path) VALUES($1,$2) RETURNING id`, folderID, "/fixtures/"+unique+".mkv").Scan(&fileID); err != nil {
		t.Fatal(err)
	}
	store := NewPostgres(pool)
	session, attempt := uuid.NewString(), uuid.NewString()
	plan := playback.PlanV3{ProtocolVersion: 3, PlanID: "plan-1", SessionID: session, RequestedMediaFileID: fileID, EffectiveMediaFileID: fileID, Delivery: playback.DeliveryOriginalHTTPV3}
	if err := store.SaveAttempt(ctx, playback.AttemptRecordV3{
		PlaybackAttemptID: attempt, SessionID: session, UserID: userID, ProfileID: "profile-1",
		RequestedMediaFileID: fileID, EffectiveMediaFileID: fileID, CurrentPlanID: "plan-1", CurrentPlan: plan,
		FrozenRecipe:      playback.ExecutableRecipeV3{Version: 1, PlanID: "plan-1", PlayMethod: playback.PlayDirect, SubtitleTrackIndex: -1, SubtitleTransportTrackIndex: -1},
		NormalizedRequest: playback.StartRequestV3{ProtocolVersion: 3, FileID: fileID, ProfileID: "profile-1", PlaybackAttemptID: attempt},
		ExpiresAt:         time.Now().Add(time.Hour),
		StartResponse:     playback.DecisionResponseV3{ProtocolVersion: playback.ProtocolV3, Outcome: playback.OutcomePlayableV3, SessionID: session, PlaybackPlan: &plan},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO playback_session_lifecycle
		(session_id, frontend, state, seq, user_id, profile_id, media_file_id, requested_media_file_id, started_at)
		VALUES ($1, 'native', 'playing', nextval('playback_session_lifecycle_seq'), $2, 'profile-1', $3, $3, NOW())`,
		session, userID, fileID); err != nil {
		t.Fatal(err)
	}
	return ctx, pool, store, session
}

func TestMarkWatchedOrdersAfterBlockedBatchDB(t *testing.T) {
	ctx, pool, plans, session := newLifecycleAttemptDB(t)
	attempt, err := plans.GetAttempt(ctx, session)
	if err != nil {
		t.Fatal(err)
	}
	store, err := pgstore.NewPostgresProvider(pool).ForUser(ctx, attempt.UserID)
	if err != nil {
		t.Fatal(err)
	}
	profile := attempt.ProfileID
	if err := store.CreateProfile(ctx, userstore.Profile{ID: profile, Name: "Viewer"}); err != nil {
		t.Fatal(err)
	}
	if err := store.SetProgress(ctx, profile, "a", 300, 1800, userstore.ProgressThresholds{}); err != nil {
		t.Fatal(err)
	}
	lock, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Rollback(ctx) }()
	if _, err := lock.Exec(ctx, "SELECT 1 FROM user_watch_progress WHERE user_id=$1 AND media_item_id='a' FOR UPDATE", attempt.UserID); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := userstore.MarkWatchedBatch(ctx, store, profile, []userstore.MarkWatchedTarget{{MediaItemID: "a"}, {MediaItemID: "b"}, {MediaItemID: "c"}}, nil)
		done <- err
	}()
	waitForLockWait(t, ctx, plans, "%INSERT INTO user_watch_progress%")
	receipt, err := plans.ApplyProgress(ctx, session, playback.ProgressSampleV3{Sequence: 1, Position: 300})
	if err != nil {
		t.Fatal(err)
	}
	sample := userstore.PlaybackSample{SessionID: session, Sequence: 1, AcceptedAt: receipt.AcceptedAt}
	write := func(item string) {
		t.Helper()
		if _, _, err := userstore.WritePlaybackProgress(ctx, store, sample, profile, item, 300, 1800, userstore.ProgressThresholds{}, userstore.VersionHints{}); err != nil {
			t.Fatal(err)
		}
	}
	write("b")
	if err := lock.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	// b had a row when the batch reached it; c was inserted by the batch
	// after the heartbeat was accepted, and that heartbeat arrives late.
	for _, item := range []string{"b", "c"} {
		write(item)
		if got, err := store.GetProgress(ctx, profile, item); err != nil || got == nil || got.PositionSeconds != 0 || !got.Completed {
			t.Fatalf("%s replay after batch = %+v, %v", item, got, err)
		}
	}
}

// A stop's receipt names when the session last played before the stop. That
// orders its position against another device, on whichever server finishes it.
func TestStopReceiptKeepsTheLastPlayedTimeDB(t *testing.T) {
	ctx, _, store, session := newLifecycleAttemptDB(t)
	apply := func(sequence int64, position float64, paused bool) time.Time {
		t.Helper()
		receipt, err := store.ApplyProgress(ctx, session, playback.ProgressSampleV3{Sequence: sequence, Position: position, IsPaused: paused})
		if err != nil {
			t.Fatal(err)
		}
		return receipt.AcceptedAt
	}
	playing := apply(1, 100, false)
	paused := apply(2, 104, true)
	if !paused.After(playing) {
		t.Fatalf("pausing at a new position kept the time %v", paused)
	}
	if repeated := apply(3, 104, true); !repeated.Equal(paused) {
		t.Fatalf("a repeated paused position moved the time from %v to %v", paused, repeated)
	}
	moved := apply(4, 200, true)
	if !moved.After(paused) {
		t.Fatal("a seek while paused kept the earlier time")
	}
	receipt, first, err := store.StopAttempt(ctx, session, uuid.NewString(), &playback.ProgressSampleV3{Sequence: 5, Position: 210})
	if err != nil || !first || receipt.Accepted == nil || receipt.Accepted.Position != 210 {
		t.Fatalf("stop = %+v first=%v err=%v", receipt, first, err)
	}
	if !receipt.PlayedAt.Equal(moved) {
		t.Fatalf("stop is ordered at %v, want the last play at %v", receipt.PlayedAt, moved)
	}

	ctx, _, store, session = newLifecycleAttemptDB(t)
	attempt, err := store.GetAttempt(ctx, session)
	if err != nil {
		t.Fatal(err)
	}
	receipt, _, err = store.StopAttempt(ctx, session, uuid.NewString(), &playback.ProgressSampleV3{Sequence: 1, Position: 20})
	if err != nil || !receipt.PlayedAt.Equal(attempt.CreatedAt) {
		t.Fatalf("stop without a heartbeat is ordered at %v (%v), want the start at %v", receipt.PlayedAt, err, attempt.CreatedAt)
	}
}

// An older server rewrites the request on a replan without the server's record
// of the start, which has to outlast that.
func TestOlderServersReplanKeepsTheMultipartStartDB(t *testing.T) {
	ctx, pool, store, session := newLifecycleAttemptDB(t)
	for _, statement := range []string{
		`UPDATE playback_v3_attempts SET normalized_request = jsonb_set(normalized_request, '{multipart_start}', '{"part_index": 2, "hold_until_seconds": 155}') WHERE session_id = $1::uuid`,
		`UPDATE playback_v3_attempts SET normalized_request = (normalized_request - 'multipart_start') || '{"quality_preference": "720p"}' WHERE session_id = $1::uuid`,
	} {
		if _, err := pool.Exec(ctx, statement, session); err != nil {
			t.Fatal(err)
		}
	}
	got, err := store.GetAttempt(ctx, session)
	if err != nil || got.NormalizedRequest.QualityPreference != "720p" || got.NormalizedRequest.MultipartStart == nil ||
		*got.NormalizedRequest.MultipartStart != (playback.MultipartStartV3{PartIndex: 2, HoldUntilSeconds: 155}) {
		t.Fatalf("request = %+v, %v, want the start kept through the rewrite", got.NormalizedRequest, err)
	}
}

// The sample that passes the point clears the hold with its own write, so a stop
// that arrives right behind it can't see an old one.
func TestPassingAMultipartHoldReleasesItDB(t *testing.T) {
	ctx, pool, store, session := newLifecycleAttemptDB(t)
	if _, err := pool.Exec(ctx, `UPDATE playback_v3_attempts
		SET normalized_request = jsonb_set(normalized_request, '{multipart_start}', '{"part_index": 2, "hold_until_seconds": 155}')
		WHERE session_id = $1::uuid`, session); err != nil {
		t.Fatal(err)
	}
	record, err := store.GetAttempt(ctx, session)
	if err != nil {
		t.Fatal(err)
	}
	users, err := pgstore.NewPostgresProvider(pool).ForUser(ctx, record.UserID)
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		sequence       int64
		position, hold float64
	}{{1, 150, 155}, {2, 160, 0}} {
		receipt, err := store.ApplyProgress(ctx, session, playback.ProgressSampleV3{Sequence: step.sequence, Position: step.position})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := userstore.WritePlaybackProgress(ctx, users, userstore.PlaybackSample{SessionID: session, Sequence: step.sequence, AcceptedAt: receipt.AcceptedAt, HoldUntil: 155},
			record.ProfileID, "held-"+session, step.position, 240, userstore.ProgressThresholds{}, userstore.VersionHints{}); err != nil {
			t.Fatal(err)
		}
		got, err := store.GetAttempt(ctx, session)
		if err != nil || got.NormalizedRequest.MultipartStart == nil || *got.NormalizedRequest.MultipartStart != (playback.MultipartStartV3{PartIndex: 2, HoldUntilSeconds: step.hold}) {
			t.Fatalf("at %v the start is %+v, %v, want a hold of %v", step.position, got.NormalizedRequest.MultipartStart, err, step.hold)
		}
	}
}

// An attempt that passed the point it protected stays free of it, including
// when a replan that began before then writes its older copy of the request.
func TestReleasedMultipartHoldSurvivesAReplanDB(t *testing.T) {
	ctx, pool, store, session := newLifecycleAttemptDB(t)
	if _, err := pool.Exec(ctx, `UPDATE playback_v3_attempts
		SET normalized_request = jsonb_set(normalized_request, '{multipart_start}', '{"part_index": 2, "hold_until_seconds": 155}')
		WHERE session_id = $1::uuid`, session); err != nil {
		t.Fatal(err)
	}
	record, err := store.GetAttempt(ctx, session)
	if err != nil || record.NormalizedRequest.MultipartStart == nil || record.NormalizedRequest.MultipartStart.HoldUntilSeconds != 155 {
		t.Fatalf("attempt = %+v, %v, want a hold at 155", record, err)
	}
	lease, err := store.BeginReplan(ctx, session, "replan-hold", "digest", "", time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.ReleaseMultipartHold(ctx, session); err != nil {
		t.Fatal(err)
	}
	replanned := *record
	replanned.CurrentPlanID, replanned.CurrentReplanRequestID = "plan-2", "replan-hold"
	replanned.CurrentPlan.PlanID = "plan-2"
	response, err := json.Marshal(replanned.StartResponse)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.CompleteReplan(ctx, session, "replan-hold", lease.LeaseToken, "", response, replanned); err != nil {
		t.Fatal(err)
	}
	got, err := store.GetAttempt(ctx, session)
	if err != nil || got.CurrentPlanID != "plan-2" || got.NormalizedRequest.MultipartStart == nil ||
		*got.NormalizedRequest.MultipartStart != (playback.MultipartStartV3{PartIndex: 2}) {
		t.Fatalf("after the replan = %+v, %v, want part 2 without a hold", got.NormalizedRequest.MultipartStart, err)
	}
}
