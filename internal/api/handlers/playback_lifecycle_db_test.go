package handlers

import (
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/playback/planstore"
	"github.com/Silo-Server/silo-server/internal/scanner"
	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

// TestPlaybackLifecycleTransitionsDB pins the lifecycle store's rules: a
// start is announced once, an unsequenced pause applies only to frontends
// that report one and only when it changes the state, and the first end
// wins: it alone is announced, every later end records its reason, and the
// history row carries its sequence number. An end that overtakes its start
// leaves a stopped row, so the late start announces nothing.
func TestPlaybackLifecycleTransitionsDB(t *testing.T) {
	ctx, pool, account := lifecycleTestDB(t)
	store := NewPGPlaybackAdminStore(pool, nil)
	started := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
	start := func(id, frontend string) (LifecycleTransition, bool) {
		t.Helper()
		got, ok, err := store.StartLifecycle(ctx, LifecycleStart{SessionID: id, Frontend: frontend, UserID: account, ProfileID: "p-1", MediaFileID: 7, RequestedMediaFileID: 7, StartedAt: started})
		if err != nil {
			t.Fatal(err)
		}
		return got, ok
	}
	end := func(id string, reason PlaybackEndReason, position float64) (LifecycleTransition, bool) {
		t.Helper()
		got, won, err := store.RecordEnd(ctx, AdminPlaybackHistoryEntry{
			SessionID: id, UserID: account, ProfileID: "p-1", MediaFileID: 7, PlayMethod: "direct_play",
			StartedAt: started.Format(time.RFC3339Nano), EndedAt: started.Add(time.Hour).Format(time.RFC3339Nano),
			EndPositionSeconds: position, EndReason: reason,
		}, LifecycleFrontendJellyfin)
		if err != nil {
			t.Fatal(err)
		}
		return got, won
	}
	historyRow := func(id string) (string, int64) {
		t.Helper()
		var reason string
		var seq int64
		if err := pool.QueryRow(ctx, `SELECT end_reason, lifecycle_seq FROM admin_playback_history WHERE session_id = $1`, id).Scan(&reason, &seq); err != nil {
			t.Fatal(err)
		}
		return reason, seq
	}

	play := uuid.NewString()
	first, ok := start(play, LifecycleFrontendJellyfin)
	if !ok || !first.Started || first.State != LifecyclePlaying {
		t.Fatalf("start = %+v ok=%v", first, ok)
	}
	if again, ok := start(play, LifecycleFrontendJellyfin); ok {
		t.Fatalf("a second start was announced: %+v", again)
	}
	pause, ok, err := store.SetLifecyclePaused(ctx, play, true)
	if err != nil || !ok || pause.State != LifecyclePaused || pause.Seq <= first.Seq {
		t.Fatalf("pause = %+v ok=%v err=%v", pause, ok, err)
	}
	if _, ok, _ := store.SetLifecyclePaused(ctx, play, true); ok {
		t.Fatal("a repeated pause was announced")
	}
	stopped, won := end(play, PlaybackEndStopped, 1800)
	if !won || stopped.EndReason != PlaybackEndStopped || stopped.Seq <= pause.Seq {
		t.Fatalf("end = %+v won=%v", stopped, won)
	}
	if later, won := end(play, PlaybackEndExpired, 1900); won || later.EndReason != PlaybackEndStopped {
		t.Fatalf("a later end = %+v won=%v; want the stop's reason, not announced", later, won)
	}
	if reason, seq := historyRow(play); reason != string(PlaybackEndStopped) || seq != stopped.Seq {
		t.Fatalf("history = %s at %d, want stopped at %d", reason, seq, stopped.Seq)
	}
	if _, ok, _ := store.SetLifecyclePaused(ctx, play, false); ok {
		t.Fatal("a stopped session resumed")
	}

	native := uuid.NewString()
	start(native, LifecycleFrontendNative)
	if _, ok, _ := store.SetLifecyclePaused(ctx, native, true); ok {
		t.Fatal("an unsequenced pause moved a native session")
	}

	early := uuid.NewString()
	if tomb, won := end(early, PlaybackEndStopped, 60); won || tomb.Seq == 0 {
		t.Fatalf("an end before the start = %+v won=%v; want a silent tombstone", tomb, won)
	}
	if late, ok := start(early, LifecycleFrontendNative); ok {
		t.Fatalf("a start after the end was announced: %+v", late)
	}

	for timing, removeBeforeLookup := range map[string]bool{"before lookup": true, "after lookup": false} {
		t.Run("sweep follows a moved fallback file/"+timing, func(t *testing.T) {
			exec := func(query string, args ...any) {
				t.Helper()
				if _, err := pool.Exec(ctx, query, args...); err != nil {
					t.Fatal(err)
				}
			}
			from, to := uuid.NewString(), uuid.NewString()
			exec(`INSERT INTO media_items(content_id, type, title)
				VALUES ($1, 'movie', 'Source'), ($2, 'movie', 'Destination')`, from, to)
			t.Cleanup(func() {
				_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id IN ($1, $2)`, from, to)
			})
			requested, effective := lifecycleTestFile(t, ctx, pool), lifecycleTestFile(t, ctx, pool)
			exec(`UPDATE media_files SET content_id = $1, file_size = 1, duration = 3600
				WHERE id IN ($2, $3)`, from, requested, effective)
			id := uuid.NewString()
			if _, _, err := store.StartLifecycle(ctx, LifecycleStart{SessionID: id, Frontend: LifecycleFrontendNative,
				UserID: account, ProfileID: "p-1", MediaFileID: effective, RequestedMediaFileID: requested, StartedAt: started}); err != nil {
				t.Fatal(err)
			}
			// The requested file can disappear on either side of the sweep's
			// lookup. A merge moves the surviving file before the history insert.
			removeRequested := func() { exec(`DELETE FROM media_files WHERE id = $1`, requested) }
			if removeBeforeLookup {
				removeRequested()
			}
			h := newKeyedPlaybackHandler(playback.NewSessionManager(0, 0), scanner.NewFileRepository(pool))
			h.AdminStore = store
			h.PlanStoreV3 = planstore.NewPostgres(pool)
			h.StoreProvider = &overtakingStores{UserStoreProvider: pgstore.NewPostgresProvider(pool), before: func() {
				if !removeBeforeLookup {
					removeRequested()
				}
				exec(`UPDATE media_files SET content_id = $1 WHERE id = $2`, to, effective)
				exec(`DELETE FROM media_items WHERE content_id = $1`, from)
			}}
			h.endLifecycleFromFacts(ctx, pool, id, PlaybackEndExpired, time.Now())
			var item string
			var file int
			if err := pool.QueryRow(ctx, `SELECT media_item_id, media_file_id FROM admin_playback_history WHERE session_id = $1`, id).Scan(&item, &file); err != nil {
				t.Fatal(err)
			}
			if item != to || file != requested {
				t.Fatalf("swept history = %s on file %d, want destination %s and requested file %d", item, file, to, requested)
			}
		})
	}
}

func lifecycleTestDB(t *testing.T) (context.Context, *pgxpool.Pool, int) {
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
	var account int
	if err := pool.QueryRow(ctx, `INSERT INTO users(username,role) VALUES($1,'user') RETURNING id`, "lifecycle-"+uuid.NewString()).Scan(&account); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM playback_sessions_sync WHERE user_id=$1`, account)
		_, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id=$1`, account)
	})
	return ctx, pool, account
}

// TestConfirmedPauseLifecycleDB pins the pause a native player confirms over
// its control socket: it moves the lifecycle row at once, so the admin list
// shows it before the next progress report, but never over progress the
// attempt accepted after the confirmation was received, even progress that
// commits while the confirmation waits on the attempt row, and never on an
// expired attempt or a stopped session.
func TestConfirmedPauseLifecycleDB(t *testing.T) {
	ctx, pool, account := lifecycleTestDB(t)
	store := NewPGPlaybackAdminStore(pool, nil)
	file := lifecycleTestFile(t, ctx, pool)
	started := time.Now().UTC()
	native := uuid.NewString()
	if _, err := pool.Exec(ctx, `INSERT INTO playback_v3_attempts
		(playback_attempt_id, session_id, user_id, profile_id, requested_media_file_id, effective_media_file_id,
		 current_plan_id, current_plan, normalized_request, expires_at, last_sequence, last_sample)
		VALUES ($1, $2::uuid, $3, 'p-1', $4, $4, 'plan-1', '{}', '{}', NOW() + interval '1 hour', 1,
		 '{"sequence":1,"position":30,"is_paused":false}')`, uuid.NewString(), native, account, file); err != nil {
		t.Fatal(err)
	}
	start, ok, err := store.StartLifecycle(ctx, LifecycleStart{SessionID: native, Frontend: LifecycleFrontendNative, UserID: account, ProfileID: "p-1", MediaFileID: file, RequestedMediaFileID: file, StartedAt: started})
	if err != nil || !ok {
		t.Fatalf("start: %v %v", ok, err)
	}
	state := func() string {
		t.Helper()
		var s string
		if err := pool.QueryRow(ctx, `SELECT state FROM playback_session_lifecycle WHERE session_id = $1`, native).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}

	pause, ok, err := store.ConfirmLifecyclePause(ctx, native, true, 1)
	if err != nil || !ok || pause.State != LifecyclePaused || pause.Seq <= start.Seq {
		t.Fatalf("confirmed pause = %+v ok=%v err=%v; want paused above %d", pause, ok, err, start.Seq)
	}
	if _, ok, _ := store.ConfirmLifecyclePause(ctx, native, true, 1); ok {
		t.Fatal("a repeated confirmation was announced")
	}

	if _, ok, err := store.ConfirmLifecyclePause(ctx, native, false, 1); err != nil || !ok || state() != LifecyclePlaying {
		t.Fatalf("confirmed resume: ok=%v err=%v state=%s", ok, err, state())
	}

	// Progress the player sent after a pause confirmation was received at
	// sequence 1 (sequence 2, still playing, so ApplyProgress leaves the
	// lifecycle row alone) holds the attempt row while that confirmation
	// waits on it: the newer sample decides.
	progress, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = progress.Rollback(context.Background()) }()
	if _, err := progress.Exec(ctx, `UPDATE playback_v3_attempts SET last_sequence = 2,
		last_sample = '{"sequence":2,"position":31,"is_paused":false}' WHERE session_id = $1::uuid`, native); err != nil {
		t.Fatal(err)
	}
	confirmed := make(chan bool, 1)
	go func() {
		_, ok, err := store.ConfirmLifecyclePause(context.Background(), native, true, 1)
		if err != nil {
			t.Error(err)
		}
		confirmed <- ok
	}()
	for deadline := time.Now().Add(5 * time.Second); ; {
		var waiting int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity
			WHERE wait_event_type = 'Lock' AND query LIKE '%playback_v3_attempts%FOR SHARE%'`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the confirmation never waited on the attempt row")
		}
		<-time.After(10 * time.Millisecond)
	}
	if err := progress.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if <-confirmed || state() != LifecyclePlaying {
		t.Fatalf("a confirmation received before newer progress overrode it: state %s", state())
	}

	// A confirmation received after that progress applies.
	if _, ok, err := store.ConfirmLifecyclePause(ctx, native, true, 2); err != nil || !ok || state() != LifecyclePaused {
		t.Fatalf("confirmation at the latest sequence: ok=%v err=%v state=%s", ok, err, state())
	}
	requireExpiredAttemptIgnoresConfirmation(t, ctx, pool, store, native, state)
	if _, _, err := store.RecordEnd(ctx, AdminPlaybackHistoryEntry{
		SessionID: native, UserID: account, ProfileID: "p-1", MediaFileID: file, PlayMethod: "direct_play",
		StartedAt: started.Format(time.RFC3339Nano), EndedAt: started.Add(time.Minute).Format(time.RFC3339Nano), EndReason: PlaybackEndStopped,
	}, LifecycleFrontendNative); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := store.ConfirmLifecyclePause(ctx, native, false, 2); err != nil || ok || state() != LifecycleStopped {
		t.Fatalf("a stopped session resumed: ok=%v err=%v state=%s", ok, err, state())
	}
}

// requireExpiredAttemptIgnoresConfirmation expires the paused session's
// attempt and checks a resume confirmation leaves the row paused: an attempt
// past its lease accepts no progress, and no confirmation either, since the
// sweep is about to end it. It renews the lease afterwards, so later checks
// exercise their own guard.
func requireExpiredAttemptIgnoresConfirmation(t *testing.T, ctx context.Context, pool *pgxpool.Pool, store *PGPlaybackAdminStore, sessionID string, state func() string) {
	t.Helper()
	setExpiry := func(interval string) {
		t.Helper()
		if _, err := pool.Exec(ctx, `UPDATE playback_v3_attempts SET expires_at = NOW() + $2::interval WHERE session_id = $1::uuid`, sessionID, interval); err != nil {
			t.Fatal(err)
		}
	}
	setExpiry("-1 second")
	if _, ok, err := store.ConfirmLifecyclePause(ctx, sessionID, false, 2); err != nil || ok || state() != LifecyclePaused {
		t.Fatalf("an expired attempt resumed: ok=%v err=%v state=%s", ok, err, state())
	}
	setExpiry("1 hour")
}

// TestLifecycleSweepSelectsWhatItCanEndDB pins that sessions still active
// never fill the sweep's batch: a hundred unheld sessions with fresh
// progress are left out, and the abandoned one behind them is selected.
func TestLifecycleSweepSelectsWhatItCanEndDB(t *testing.T) {
	ctx, pool, account := lifecycleTestDB(t)
	file := lifecycleTestFile(t, ctx, pool)
	insert := func(attemptAge time.Duration) string {
		t.Helper()
		id := uuid.NewString()
		if _, err := pool.Exec(ctx, `INSERT INTO playback_session_lifecycle
			(session_id, frontend, state, seq, user_id, profile_id, media_file_id, requested_media_file_id, started_at, updated_at)
			VALUES ($1, 'native', 'playing', nextval('playback_session_lifecycle_seq'), $2, 'p-1', $3, $3, NOW() - interval '2 hours', NOW() - interval '2 hours')`,
			id, account, file); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO playback_v3_attempts
			(playback_attempt_id, session_id, user_id, profile_id, requested_media_file_id, effective_media_file_id,
			 current_plan_id, current_plan, normalized_request, expires_at, updated_at)
			VALUES ($1, $2::uuid, $3, 'p-1', $4, $4, 'plan-1', '{}', '{}', NOW() + interval '1 hour', $5)`,
			uuid.NewString(), id, account, file, time.Now().Add(-attemptAge)); err != nil {
			t.Fatal(err)
		}
		return id
	}
	active := map[string]bool{}
	for range lifecycleSweepBatch {
		active[insert(time.Second)] = true
	}
	abandoned := insert(time.Hour)
	candidates, err := loadLifecycleCandidates(ctx, pool, time.Now(), "")
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, c := range candidates {
		if active[c.sessionID] {
			t.Fatalf("an active session was selected: %s", c.sessionID)
		}
		found = found || c.sessionID == abandoned
	}
	if !found {
		t.Fatalf("the abandoned session was not selected among %d candidates", len(candidates))
	}
}

// TestLifecycleSweepEndsStalledPlaysDB pins that a native play no server holds
// ends once it stops progressing, although its client still reports the same
// position, and that its requests are then told to leave (stalledStopID). A
// play that progressed, whose progress is unknown, or whose last report was a
// pause (the paused timeout's) goes on, and so does one a node is sending
// media; a node's playlists alone do not keep one.
func TestLifecycleSweepEndsStalledPlaysDB(t *testing.T) {
	ctx, pool, account := lifecycleTestDB(t)
	file := lifecycleTestFile(t, ctx, pool)
	limit := playback.NoProgressSessionGrace + playback.SharedProgressMargin
	insert := func(state string, progressAge time.Duration) string {
		t.Helper()
		id := uuid.NewString()
		if _, err := pool.Exec(ctx, `INSERT INTO playback_session_lifecycle
			(session_id, frontend, state, seq, user_id, profile_id, media_file_id, requested_media_file_id, started_at, updated_at, activity_at)
			VALUES ($1, 'native', $2, nextval('playback_session_lifecycle_seq'), $3, 'p-1', $4, $4, NOW() - interval '2 hours', NOW() - interval '2 hours',
				CASE WHEN $5::float8 > 0 THEN NOW() - make_interval(secs => $5) END)`,
			id, state, account, file, progressAge.Seconds()); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO playback_v3_attempts
			(playback_attempt_id, session_id, user_id, profile_id, requested_media_file_id, effective_media_file_id,
			 current_plan_id, current_plan, normalized_request, expires_at, updated_at, last_sample)
			VALUES ($1, $2::uuid, $3, 'p-1', $4, $4, 'plan-1', '{}', '{}', NOW() + interval '1 hour', NOW(),
				jsonb_build_object('sequence', 1, 'position', 42, 'is_paused', $5::text = 'paused'))`,
			uuid.NewString(), id, account, file, state); err != nil {
			t.Fatal(err)
		}
		return id
	}
	want := map[string]bool{
		insert("playing", limit+time.Minute): true,
		insert("playing", limit-time.Minute): false,
		insert("paused", limit+time.Minute):  false,
		insert("playing", 0):                 false,
	}
	offline := insert("playing", limit+time.Minute)
	if _, err := pool.Exec(ctx, `UPDATE playback_v3_attempts SET updated_at=NOW()-interval '1 hour' WHERE session_id=$1`, offline); err != nil {
		t.Fatal(err)
	}
	served := insert("playing", limit+time.Minute)
	polling := insert("playing", limit+time.Minute)
	want[served], want[polling] = false, true

	mgr := playback.NewSessionManager(0, 0)
	mgr.SetDeliveryActivityReader(func(context.Context, []playback.Session) (map[string]playback.NodeDelivery, error) {
		now := time.Now()
		return map[string]playback.NodeDelivery{served: {Contact: now, Media: now}, polling: {Contact: now}}, nil
	})
	h := newKeyedPlaybackHandler(mgr)
	h.UseSharedPlanStore(planstore.NewPostgres(pool))
	h.AdminStore = NewPGPlaybackAdminStore(pool, nil)
	h.StreamDeny = relayStreamDeny(t)
	h.sweepLifecycle(ctx, pool, time.Now())
	var offlineStop string
	if err := pool.QueryRow(ctx, `SELECT stop_id::text FROM playback_v3_attempts WHERE session_id=$1`, offline).Scan(&offlineStop); err != nil || offlineStop != expiredStopID(offline) {
		t.Fatalf("offline play stopped with %q, %v; want recoverable expiry", offlineStop, err)
	}
	for id, ended := range want {
		var stopID *string
		if err := pool.QueryRow(ctx, `SELECT stop_id::text FROM playback_v3_attempts WHERE session_id = $1`, id).Scan(&stopID); err != nil {
			t.Fatal(err)
		}
		if got := stopID != nil && *stopID == stalledStopID(id); got != ended || h.StreamDeny.Denied(ctx, id) != ended {
			t.Errorf("session %s (served %s, polling %s): ended %v, denied %v; want %v", id, served, polling, got, h.StreamDeny.Denied(ctx, id), ended)
		}
	}
}

func lifecycleTestFile(t *testing.T, ctx context.Context, pool *pgxpool.Pool) int {
	t.Helper()
	var folder, file int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders(type,name) VALUES('movies',$1) RETURNING id`, "lc-"+uuid.NewString()).Scan(&folder); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id=$1`, folder) })
	if err := pool.QueryRow(ctx, `INSERT INTO media_files(media_folder_id,file_path) VALUES($1,$2) RETURNING id`, folder, "/lc/"+uuid.NewString()+".mkv").Scan(&file); err != nil {
		t.Fatal(err)
	}
	return file
}

// seedAbandonedNativePlay stores a native play that started at 900 s an hour
// ago and went away. A reported one had its sample at lastPosition accepted
// through the plan store ten minutes ago; an unreported one (lastPosition 0)
// never sent a sample.
func seedAbandonedNativePlay(t *testing.T, ctx context.Context, pool *pgxpool.Pool, plans *planstore.Postgres, account, file int, session string, lastPosition float64, stalled bool) {
	t.Helper()
	facts, _ := json.Marshal(map[string]any{"session_id": session, "user_id": account, "profile_id": "p-1",
		"media_file_id": file, "play_method": "direct_play", "position_seconds": 900})
	if _, err := pool.Exec(ctx, `INSERT INTO playback_session_lifecycle
		(session_id, frontend, state, seq, user_id, profile_id, media_file_id, requested_media_file_id, started_at, updated_at, start_facts, activity_at)
		VALUES ($1, 'native', 'playing', nextval('playback_session_lifecycle_seq'), $2, 'p-1', $3, $3, NOW() - interval '1 hour', NOW() - interval '10 minutes', $4::jsonb, NOW() - interval '1 hour')`,
		session, account, file, string(facts)); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO playback_v3_attempts
		(playback_attempt_id, session_id, user_id, profile_id, requested_media_file_id, effective_media_file_id,
		 current_plan_id, current_plan, normalized_request, expires_at, created_at, updated_at)
		VALUES ($1, $2::uuid, $3, 'p-1', $4, $4, 'plan-1', '{}', '{}', NOW() + interval '1 hour', NOW() - interval '1 hour', NOW() - interval '1 hour')`,
		uuid.NewString(), session, account, file); err != nil {
		t.Fatal(err)
	}
	if lastPosition > 0 {
		if _, err := plans.ApplyProgress(ctx, session, playback.ProgressSampleV3{Sequence: 75, Position: lastPosition}); err != nil {
			t.Fatal(err)
		}
		// Keep recent contact for a stalled play, but age its sample like the idle plays.
		var stamped bool
		if err := pool.QueryRow(ctx, `UPDATE playback_v3_attempts
			SET updated_at = CASE WHEN $2 THEN NOW() ELSE NOW() - interval '10 minutes' END,
			    last_sample = jsonb_set(last_sample, '{accepted_at}', to_jsonb((last_sample->>'accepted_at')::timestamptz - interval '10 minutes'))
			WHERE session_id = $1::uuid
			RETURNING last_sample IS NOT NULL`, session, stalled).Scan(&stamped); err != nil || !stamped {
			t.Fatalf("the accepted sample carries no accept time: stamped=%v err=%v", stamped, err)
		}
	}
}

// TestLifecycleSweepExpiryKeepsANewerResumePointDB pins issue #6122 on the
// path that broke: a native session no server holds expires through the
// sweep, on the first try and when the sweep finishes an expiry whose
// finalizer died. A newer play's resume point written after the session's
// last report stays, also when the session committed a replan after that
// write without reporting again; a session that reached the end still marks
// the item watched without moving that resume point. With no write since, the
// expiry still records the session's last position. Each play keeps its
// history row either way.
func TestLifecycleSweepExpiryKeepsANewerResumePointDB(t *testing.T) {
	ctx, pool, account := lifecycleTestDB(t)
	provider := pgstore.NewPostgresProvider(pool)
	store, err := provider.ForUser(ctx, account)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.CreateProfile(ctx, userstore.Profile{ID: "p-1", Name: "Viewer"}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, table := range []string{"admin_playback_history", "playback_session_lifecycle", "playback_v3_attempts",
			"playback_stop_commits", "user_watch_history", "user_watch_progress", "user_profiles"} {
			_, _ = pool.Exec(context.Background(), `DELETE FROM `+table+` WHERE user_id = $1`, account)
		}
	})
	plans := planstore.NewPostgres(pool)
	files := map[int]*models.MediaFile{}
	type play struct {
		item, session                                    string
		lastPosition, wantPosition                       float64
		newerPlay, retried, replanned, stalled           bool
		finished, cleared, savedHeartbeat, wantCompleted bool
	}
	plays := []*play{
		{item: "newer", lastPosition: 1095, newerPlay: true, wantCompleted: true},
		{item: "newer-retried", lastPosition: 1095, newerPlay: true, retried: true, wantCompleted: true},
		{item: "newer-stalled", lastPosition: 1095, newerPlay: true, stalled: true, wantCompleted: true},
		{item: "newer-then-replanned", lastPosition: 1095, newerPlay: true, replanned: true, wantCompleted: true},
		{item: "newer-unreported", newerPlay: true, wantCompleted: true},
		{item: "finished-then-newer", lastPosition: 1380, newerPlay: true, finished: true, wantPosition: 300, wantCompleted: true},
		{item: "finished-then-cleared", lastPosition: 1380, newerPlay: true, finished: true, cleared: true, wantCompleted: true},
		{item: "idle", lastPosition: 1095, wantPosition: 1095},
		{item: "threshold-changed", lastPosition: 1200, savedHeartbeat: true, retried: true, wantCompleted: true},
	}
	for _, p := range plays {
		file := lifecycleTestFile(t, ctx, pool)
		p.item = "episode:6122-" + p.item + "-" + uuid.NewString()
		files[file] = &models.MediaFile{ID: file, ContentID: p.item, Duration: 1384}
		p.session = uuid.NewString()
		seedAbandonedNativePlay(t, ctx, pool, plans, account, file, p.session, p.lastPosition, p.stalled)
		if err := store.SetProgressAt(ctx, "p-1", p.item, 600, 1384, false, time.Now().Add(-time.Hour)); err != nil {
			t.Fatal(err)
		}
		if p.savedHeartbeat {
			// The heartbeat persisted at the default 90% threshold. A later
			// finalizer sees an 85% threshold and must clear this same sample.
			receipt, err := plans.ApplyProgress(ctx, p.session, playback.ProgressSampleV3{Sequence: 75, Position: p.lastPosition})
			if err != nil || receipt.Outcome != playback.ProgressReplayedV3 {
				t.Fatalf("replay = %+v, %v", receipt, err)
			}
			sample := userstore.PlaybackSample{SessionID: p.session, Sequence: 75, AcceptedAt: receipt.AcceptedAt}
			if written, _, err := userstore.WritePlaybackProgress(ctx, store, sample, "p-1", p.item, p.lastPosition, 1384, userstore.ProgressThresholds{}, userstore.VersionHints{FileID: file}); err != nil || !written {
				t.Fatalf("heartbeat written = %v, %v", written, err)
			}
		}
		if p.retried {
			// An earlier sweep stopped the attempt and its finalizer died.
			if stopped, err := plans.ExpireIdleAttempt(ctx, p.session, expiredStopID(p.session), time.Now().Add(-lifecyclePlayingGrace)); err != nil || !stopped {
				t.Fatalf("expire: stopped=%v err=%v", stopped, err)
			}
		}
		if p.newerPlay {
			at := time.Now().Add(-8 * time.Minute)
			if p.lastPosition == 0 {
				// Start read 900 s before transport preparation. The other
				// play finished before SaveAttempt inserted the attempt.
				at = time.Now().Add(-61 * time.Minute)
			}
			writeNewerPlay(t, store, "p-1", p.item, 1384, p.finished, p.cleared, at)
		}
		if p.replanned {
			// The session then switched plans without reporting progress.
			if _, err := pool.Exec(ctx, `UPDATE playback_v3_attempts SET current_plan_id = 'plan-2', updated_at = NOW() - interval '6 minutes'
				WHERE session_id = $1::uuid`, p.session); err != nil {
				t.Fatal(err)
			}
		}
	}

	h := newKeyedPlaybackHandler(playback.NewSessionManager(0, 0), mapPlaybackFileResolver{files: files})
	h.PlanStoreV3 = plans
	h.AdminStore = NewPGPlaybackAdminStore(pool, nil)
	h.SettingsRepo = &mutablePlaybackSettingsV3{values: map[string]string{"playback.watched_threshold": "85"}}
	h.StoreProvider = provider
	h.sweepLifecycle(ctx, pool, time.Now())

	for _, p := range plays {
		var endReason string
		if err := pool.QueryRow(ctx, `SELECT COALESCE(end_reason, '') FROM admin_playback_history WHERE session_id = $1`, p.session).Scan(&endReason); err != nil || endReason != string(PlaybackEndExpired) {
			t.Fatalf("%s: end = %q, %v; want expired", p.item, endReason, err)
		}
		progress, err := store.GetProgress(ctx, "p-1", p.item)
		if err != nil || progress == nil {
			t.Fatalf("%s: progress %+v, %v", p.item, progress, err)
		}
		if progress.PositionSeconds != p.wantPosition || progress.Completed != p.wantCompleted {
			t.Errorf("%s: progress = %v s completed=%t, want %v s completed=%t", p.item,
				progress.PositionSeconds, progress.Completed, p.wantPosition, p.wantCompleted)
		}
		var history int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM user_watch_history WHERE user_id = $1 AND media_item_id = $2`, account, p.item).Scan(&history); err != nil || history != 1 {
			t.Errorf("%s: %d history rows, %v; want the expired play's", p.item, history, err)
		}
	}
}

// TestPlaybackProgressStatementBudgetDB pins what one progress report costs.
// Every player sends one every few seconds, so it is the most frequent write
// the server has. On a server that coordinates no Remote devices, a play outside
// a Watch Party, short of the watched threshold and with no multipart hold,
// saves a new sample in six statements: one reads the attempt, two lock it and
// record the sample, and three take the profile's shared history lock, lock the
// attempt again and write the resume point. A report that a hold keeps from
// saving may send five.
func TestPlaybackProgressStatementBudgetDB(t *testing.T) {
	_, pool, account := lifecycleTestDB(t)
	_, traced, counter := newCountedPools(t)
	fileID := lifecycleTestFile(t, t.Context(), pool)
	ctx := apimw.SetProfileID(apimw.SetClaims(t.Context(), &auth.Claims{UserID: account}), "p-1")

	manager := playback.NewSessionManager(0, 0)
	session, err := manager.StartSession(account, "p-1", fileID, playback.PlayDirect, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := planstore.NewPostgres(pool).SaveAttempt(ctx, playback.AttemptRecordV3{
		PlaybackAttemptID: uuid.NewString(), SessionID: session.ID, UserID: account, ProfileID: "p-1",
		RequestedMediaFileID: fileID, EffectiveMediaFileID: fileID, ExpiresAt: time.Now().Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	h := newKeyedPlaybackHandler(manager, testPlaybackFileResolver{file: &models.MediaFile{ID: fileID, ContentID: "movie-budget", Duration: 3600}})
	h.InstallationID = serviceInstallation
	h.PlanStoreV3 = planstore.NewPostgres(traced)
	h.StoreProvider = pgstore.NewPostgresProvider(traced)
	caller := PlaybackCaller{UserID: account, ProfileID: "p-1", InstallationID: serviceInstallation}

	counter.reset()
	report := func(sequence int64, position float64, paused bool, budget int) {
		t.Helper()
		view, err := h.ApplyProgressV2(ctx, caller, session.ID, PlaybackProgressCommand{Sequence: sequence, Position: position, IsPaused: paused})
		if err != nil || view.Outcome != PlaybackOutcomeApplied {
			t.Fatalf("report %d = %+v, %v", sequence, view, err)
		}
		if statements := counter.reset(); statements > budget {
			t.Fatalf("report %d sent %d statements, want at most %d", sequence, statements, budget)
		}
	}
	report(1, 600, false, 6)
	report(2, 1200, true, 6)
	report(3, 1200, true, 6) // a paused client repeats its position
	if _, err := pool.Exec(ctx, `UPDATE playback_v3_attempts
		SET normalized_request = jsonb_set(normalized_request, '{multipart_start}', '{"part_index":1,"hold_until_seconds":3000}')
		WHERE session_id = $1::uuid`, session.ID); err != nil {
		t.Fatal(err)
	}
	report(4, 1300, false, 5) // below the place its start protects
	var position float64
	if err := pool.QueryRow(ctx, `SELECT position_seconds FROM user_watch_progress WHERE user_id = $1 AND media_item_id = 'movie-budget'`, account).Scan(&position); err != nil || position != 1200 {
		t.Fatalf("resume point = %v, %v; want 1200", position, err)
	}
}

// overtakingStores runs before once, as the progress writer opens its store.
type overtakingStores struct {
	userstore.UserStoreProvider
	before func()
}

func (s *overtakingStores) ForUser(ctx context.Context, userID int) (userstore.UserStore, error) {
	if before := s.before; before != nil {
		s.before = nil
		before()
	}
	return s.UserStoreProvider.ForUser(ctx, userID)
}

// TestOvertakenReportAppliesTheLatestSampleDB covers a report that saves
// nothing of its own while another replica accepts a newer one: the replica
// that holds the live session must still end at the newer sample.
func TestOvertakenReportAppliesTheLatestSampleDB(t *testing.T) {
	_, pool, account := lifecycleTestDB(t)
	fileID := lifecycleTestFile(t, t.Context(), pool)
	ctx := apimw.SetProfileID(apimw.SetClaims(t.Context(), &auth.Claims{UserID: account}), "p-1")
	caller := PlaybackCaller{UserID: account, ProfileID: "p-1", InstallationID: serviceInstallation}
	for name, tc := range map[string]struct {
		hold          float64
		first, second PlaybackProgressCommand
	}{
		"paused":     {0, PlaybackProgressCommand{Sequence: 1, Position: 600, IsPaused: true}, PlaybackProgressCommand{Sequence: 2, Position: 605}},
		"under hold": {3000, PlaybackProgressCommand{Sequence: 1, Position: 600}, PlaybackProgressCommand{Sequence: 2, Position: 605, IsPaused: true}},
	} {
		t.Run(name, func(t *testing.T) {
			manager := playback.NewSessionManager(0, 0)
			session, err := manager.StartSession(account, "p-1", fileID, playback.PlayDirect, false)
			if err != nil {
				t.Fatal(err)
			}
			record := playback.AttemptRecordV3{
				PlaybackAttemptID: uuid.NewString(), SessionID: session.ID, UserID: account, ProfileID: "p-1",
				RequestedMediaFileID: fileID, EffectiveMediaFileID: fileID, ExpiresAt: time.Now().Add(time.Hour),
			}
			record.NormalizedRequest.MultipartStart = &playback.MultipartStartV3{PartIndex: 1, HoldUntilSeconds: tc.hold}
			if err := planstore.NewPostgres(pool).SaveAttempt(ctx, record); err != nil {
				t.Fatal(err)
			}
			replica := func(manager *playback.SessionManager) *PlaybackHandler {
				h := newKeyedPlaybackHandler(manager, testPlaybackFileResolver{file: &models.MediaFile{ID: fileID, ContentID: "movie-overtaken", Duration: 3600}})
				h.InstallationID = serviceInstallation
				h.PlanStoreV3 = planstore.NewPostgres(pool)
				h.StoreProvider = pgstore.NewPostgresProvider(pool)
				return h
			}
			holder, other := replica(manager), replica(playback.NewSessionManager(0, 0))
			stores := &overtakingStores{UserStoreProvider: holder.StoreProvider, before: func() {
				if _, err := other.ApplyProgressV2(ctx, caller, session.ID, tc.second); err != nil {
					t.Errorf("the other replica's report: %v", err)
				}
			}}
			holder.StoreProvider = stores
			if _, err := holder.ApplyProgressV2(ctx, caller, session.ID, tc.first); err != nil {
				t.Fatal(err)
			}
			if stores.before != nil {
				t.Fatal("precondition: the other replica did not report before the write")
			}
			live, err := manager.GetSession(session.ID)
			if err != nil || live.Position != tc.second.Position || live.IsPaused != tc.second.IsPaused {
				t.Fatalf("live session = %+v, %v; want the newer sample %+v", live, err, tc.second)
			}
		})
	}
}
