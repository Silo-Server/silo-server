package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/auth"
	evt "github.com/Silo-Server/silo-server/internal/events"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/playback/planstore"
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
}

type recordedStartSession struct {
	session *AdminPlaybackSessionView
}

func (e *recordedStartSession) EncodePlaybackLifecycleEvent(view PlaybackLifecycleEventView) any {
	e.session = view.Session
	return view.Transition
}

// TestNativeSessionsListLifecycleDB pins the native list's lifecycle
// projection: a row takes its pause state and number from the lifecycle row
// together, a session the lifecycle says stopped is left out, and a native
// session no server holds but whose attempt is live is listed from the row
// it recorded at start, at the attempt's last position.
func TestNativeSessionsListLifecycleDB(t *testing.T) {
	ctx, pool, account := lifecycleTestDB(t)
	var folder, file int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders(type,name) VALUES('movies',$1) RETURNING id`, "lc-"+uuid.NewString()).Scan(&folder); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id=$1`, folder) })
	if err := pool.QueryRow(ctx, `INSERT INTO media_files(media_folder_id,file_path) VALUES($1,$2) RETURNING id`, folder, "/lc/"+uuid.NewString()+".mkv").Scan(&file); err != nil {
		t.Fatal(err)
	}
	synced, ended, unheld := uuid.NewString(), uuid.NewString(), uuid.NewString()
	resumed, cycled, steady := uuid.NewString(), uuid.NewString(), uuid.NewString()
	// The start below sorts after another live session.
	later := uuid.NewString()
	if later < synced {
		later, synced = synced, later
	}
	syncedPaused := map[string]bool{later: false, synced: false, ended: false, resumed: true, cycled: false, steady: false}
	for id, paused := range syncedPaused {
		if _, err := pool.Exec(ctx, `INSERT INTO playback_sessions_sync (session_id, user_id, profile_id, media_file_id, play_method, reporting_node, started_at, updated_at, last_sync_at, is_paused, position_updated_at)
			VALUES ($1, $2, 'p-1', $3, 'direct_play', 'node-1', NOW(), NOW(), NOW(), $4, NOW() - interval '1 minute')`, id, account, file, paused); err != nil {
			t.Fatal(err)
		}
	}
	lifecycle := func(id, state string, facts any) int64 {
		t.Helper()
		raw, _ := json.Marshal(facts)
		var seq int64
		reason := any(nil)
		if state == LifecycleStopped {
			reason = "stopped"
		}
		if err := pool.QueryRow(ctx, `INSERT INTO playback_session_lifecycle
			(session_id, frontend, state, end_reason, seq, user_id, profile_id, media_file_id, requested_media_file_id, started_at, start_facts)
			VALUES ($1, 'native', $2, $3, nextval('playback_session_lifecycle_seq'), $4, 'p-1', $5, $5, NOW(), $6::jsonb) RETURNING seq`,
			id, state, reason, account, file, string(raw)).Scan(&seq); err != nil {
			t.Fatal(err)
		}
		return seq
	}
	pausedSeq := lifecycle(synced, LifecyclePaused, map[string]any{})
	lifecycle(ended, LifecycleStopped, map[string]any{})
	lifecycle(resumed, LifecyclePlaying, map[string]any{})
	lifecycle(cycled, LifecyclePlaying, map[string]any{})
	lifecycle(steady, LifecyclePlaying, map[string]any{})
	// The steady session's last transition predates its synced position.
	if _, err := pool.Exec(ctx, `UPDATE playback_session_lifecycle SET updated_at = NOW() - interval '2 minutes' WHERE session_id = $1`, steady); err != nil {
		t.Fatal(err)
	}
	lifecycle(unheld, LifecyclePlaying, map[string]any{
		"session_id": unheld, "user_id": account, "profile_id": "p-1", "media_file_id": file,
		"play_method": "direct_play", "started_at": time.Now().UTC(), "client_name": "Silo Web",
	})
	if _, err := pool.Exec(ctx, `INSERT INTO playback_v3_attempts
		(playback_attempt_id, session_id, user_id, profile_id, requested_media_file_id, effective_media_file_id,
		 current_plan_id, current_plan, normalized_request, expires_at, last_sequence, last_sample)
		VALUES ($1, $2::uuid, $3, 'p-1', $4, $4, 'plan-1', '{}', '{}', NOW() + interval '1 hour', 3,
		 '{"sequence":3,"position":1234.5,"is_paused":false}')`, uuid.NewString(), unheld, account, file); err != nil {
		t.Fatal(err)
	}

	admin := &AdminHandler{pool: pool}
	// When the server could not render a detached row, the start event
	// should still carry this session's synced row.
	event := &recordedStartSession{}
	h := &PlaybackHandler{
		AdminStore: NewPGPlaybackAdminStore(pool, nil), EventsHub: evt.NewHub("test", nil),
		LifecycleViews: admin, LifecycleEncoder: event,
	}
	h.SessionStarted(ctx, &playback.Session{ID: later, UserID: account, ProfileID: "p-1", MediaFileID: file, StartedAt: time.Now()}, LifecycleFrontendNative)
	if event.session == nil || event.session.SessionID != later {
		t.Errorf("start event session = %+v, want %s", event.session, later)
	}
	rows, err := admin.ReadAdminPlaybackSessions(ctx, PlaybackSessionsQuery{UserID: account}, "", 50)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]AdminPlaybackSessionView{}
	for _, row := range rows {
		got[row.SessionID] = row
	}
	if row, ok := got[synced]; !ok || !row.IsPaused || row.LifecycleSeq == nil || *row.LifecycleSeq != pausedSeq {
		t.Errorf("synced row = %+v, want paused at %d", row, pausedSeq)
	}
	// Until the sync row catches up with a resume, its position time
	// predates the pause, so the row must not offer one to extrapolate from.
	if row := got[resumed]; row.IsPaused || row.PositionUpdatedAt != nil {
		t.Errorf("resumed row = paused %v, position time %v; want playing with no position time", row.IsPaused, row.PositionUpdatedAt)
	}
	// A pause and a resume between two syncs leave both rows playing, but
	// the position's time still predates them.
	if row := got[cycled]; row.PositionUpdatedAt != nil {
		t.Errorf("cycled row position time = %v, want none before its last transition", row.PositionUpdatedAt)
	}
	if row := got[steady]; row.PositionUpdatedAt == nil {
		t.Error("a row whose sync and lifecycle agree lost its position time")
	}
	if _, ok := got[ended]; ok {
		t.Error("a session the lifecycle says stopped is listed")
	}
	if row, ok := got[unheld]; !ok || row.PositionSeconds != 1234.5 || row.ClientName != "Silo Web" || row.ReportingNode != "" {
		t.Errorf("unheld row = %+v (listed %v), want the start row at the attempt's position", row, ok)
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

// TestPlaybackLifecycleOrderAndStartStateDB covers two orderings the events
// promise: an end that waits behind a pause still takes a higher number than
// that pause, and a start announces the pause state the attempt had already
// accepted rather than assuming playing.
func TestPlaybackLifecycleOrderAndStartStateDB(t *testing.T) {
	ctx, pool, account := lifecycleTestDB(t)
	store := NewPGPlaybackAdminStore(pool, nil)
	file := lifecycleTestFile(t, ctx, pool)
	started := time.Now().UTC()

	play := uuid.NewString()
	if _, ok, err := store.StartLifecycle(ctx, LifecycleStart{SessionID: play, Frontend: LifecycleFrontendJellyfin, UserID: account, ProfileID: "p-1", MediaFileID: file, RequestedMediaFileID: file, StartedAt: started}); err != nil || !ok {
		t.Fatalf("start: %v %v", ok, err)
	}
	// A pause holds the row while the end is already waiting on it.
	pause, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pause.Rollback(context.Background()) }()
	if _, err := pause.Exec(ctx, `SELECT 1 FROM playback_session_lifecycle WHERE session_id = $1 FOR UPDATE`, play); err != nil {
		t.Fatal(err)
	}
	ended := make(chan LifecycleTransition, 1)
	go func() {
		end, _, err := store.RecordEnd(context.Background(), AdminPlaybackHistoryEntry{
			SessionID: play, UserID: account, ProfileID: "p-1", MediaFileID: file, PlayMethod: "direct_play",
			StartedAt: started.Format(time.RFC3339Nano), EndedAt: started.Add(time.Minute).Format(time.RFC3339Nano), EndReason: PlaybackEndStopped,
		}, LifecycleFrontendJellyfin)
		if err != nil {
			t.Error(err)
		}
		ended <- end
	}()
	// Wait until the end is blocked on the row the pause holds.
	for deadline := time.Now().Add(5 * time.Second); ; {
		var waiting int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity
			WHERE wait_event_type = 'Lock' AND query LIKE '%INSERT INTO playback_session_lifecycle%'`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the end never waited on the paused row")
		}
		<-time.After(10 * time.Millisecond)
	}
	var pauseSeq int64
	if err := pause.QueryRow(ctx, `UPDATE playback_session_lifecycle SET state='paused', seq=nextval('playback_session_lifecycle_seq')
		WHERE session_id = $1 RETURNING seq`, play).Scan(&pauseSeq); err != nil {
		t.Fatal(err)
	}
	if err := pause.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if end := <-ended; end.Seq <= pauseSeq {
		t.Fatalf("end seq %d is not above the pause it waited for (%d)", end.Seq, pauseSeq)
	}

	native := uuid.NewString()
	if _, err := pool.Exec(ctx, `INSERT INTO playback_v3_attempts
		(playback_attempt_id, session_id, user_id, profile_id, requested_media_file_id, effective_media_file_id,
		 current_plan_id, current_plan, normalized_request, expires_at, last_sequence, last_sample)
		VALUES ($1, $2::uuid, $3, 'p-1', $4, $4, 'plan-1', '{}', '{}', NOW() + interval '1 hour', 1,
		 '{"sequence":1,"position":30,"is_paused":true}')`, uuid.NewString(), native, account, file); err != nil {
		t.Fatal(err)
	}
	start, ok, err := store.StartLifecycle(ctx, LifecycleStart{SessionID: native, Frontend: LifecycleFrontendNative, UserID: account, ProfileID: "p-1", MediaFileID: file, RequestedMediaFileID: file, StartedAt: started})
	if err != nil || !ok || start.State != LifecyclePaused {
		t.Fatalf("start after an accepted pause = %+v ok=%v err=%v; want paused", start, ok, err)
	}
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

// TestLifecycleSweepOffersJellyfinPlaysWithoutMediaDB pins that an unheld
// Jellyfin play no server or node sends media for is offered to the claim by
// its progress, however recent its contact, while one a proxy node is sending
// media for is not offered and is remembered as progressing.
func TestLifecycleSweepOffersJellyfinPlaysWithoutMediaDB(t *testing.T) {
	ctx, pool, account := lifecycleTestDB(t)
	file := lifecycleTestFile(t, ctx, pool)
	insert := func() string {
		t.Helper()
		id := uuid.NewString()
		if _, err := pool.Exec(ctx, `INSERT INTO playback_session_lifecycle
			(session_id, frontend, state, seq, user_id, profile_id, media_file_id, requested_media_file_id, started_at, updated_at, activity_at)
			VALUES ($1, 'jellyfin', 'paused', nextval('playback_session_lifecycle_seq'), $2, 'p-1', $3, $3, NOW() - interval '2 hours',
				NOW() - interval '1 minute', NOW() - interval '1 hour')`, id, account, file); err != nil {
			t.Fatal(err)
		}
		return id
	}
	stuck, served := insert(), insert()
	mgr := playback.NewSessionManager(0, 0)
	mgr.SetDeliveryActivityReader(func(context.Context, []playback.Session) (map[string]playback.NodeDelivery, error) {
		now := time.Now()
		return map[string]playback.NodeDelivery{served: {Contact: now, Media: now}, stuck: {Contact: now}}, nil
	})
	offered := map[string]bool{}
	mgr.SetCompatExpiryClaimer(func(_ context.Context, candidates []playback.SessionExpiryCandidate) (map[string]bool, error) {
		for _, c := range candidates {
			offered[c.ID] = c.ByProgress
		}
		return map[string]bool{}, nil
	})
	store := planstore.NewPostgres(pool)
	h := newKeyedPlaybackHandler(mgr)
	h.UseSharedPlanStore(store)
	h.sweepLifecycle(ctx, pool, time.Now())
	if byProgress, ok := offered[stuck]; !ok || !byProgress {
		t.Errorf("the play without media was offered=%v by progress=%v, want both", ok, byProgress)
	}
	if _, ok := offered[served]; ok {
		t.Error("the play a node is sending media for was offered")
	}
	ages, err := store.ProgressAges(ctx, []string{served})
	if age, ok := ages[served]; err != nil || !ok || age > time.Minute {
		t.Errorf("the served play's progress = %v, %v, %v; want its media", age, ok, err)
	}
}

// TestLifecycleSweepPassesLiveJellyfinPlaysDB pins that plays the sweep cannot
// end never starve it. A hundred unheld Jellyfin plays the expiry claim refuses
// (a report arrived) stay candidates, but the next sweep takes the next page,
// which reaches the abandoned play after them and starts the sweep over, even
// when their activity has moved past the abandoned play's meanwhile.
func TestLifecycleSweepPassesLiveJellyfinPlaysDB(t *testing.T) {
	ctx, pool, account := lifecycleTestDB(t)
	file := lifecycleTestFile(t, ctx, pool)
	insert := func(id string, idle time.Duration) string {
		t.Helper()
		if _, err := pool.Exec(ctx, `INSERT INTO playback_session_lifecycle
			(session_id, frontend, state, seq, user_id, profile_id, media_file_id, requested_media_file_id, started_at, updated_at)
			VALUES ($1, 'jellyfin', 'playing', nextval('playback_session_lifecycle_seq'), $2, 'p-1', $3, $3, NOW() - interval '3 hours', $4)`,
			id, account, file, time.Now().Add(-idle)); err != nil {
			t.Fatal(err)
		}
		return id
	}
	// Ids sort the abandoned play after the others.
	for range lifecycleSweepBatch {
		insert("00000000"+uuid.NewString()[8:], 2*time.Hour)
	}
	abandoned := insert("ffffffff"+uuid.NewString()[8:], time.Hour)
	mgr := playback.NewSessionManager(0, 0)
	offered := map[string]bool{}
	mgr.SetCompatExpiryClaimer(func(_ context.Context, candidates []playback.SessionExpiryCandidate) (map[string]bool, error) {
		for _, c := range candidates {
			offered[c.ID] = true
		}
		return map[string]bool{}, nil // every play reported after the cutoff
	})
	now := time.Now()
	h := newKeyedPlaybackHandler(mgr)
	h.sweepLifecycle(ctx, pool, now)
	if len(offered) != lifecycleSweepBatch || offered[abandoned] || h.lifecycleCursor == "" {
		t.Fatalf("first sweep offered %d plays, next page after %q; want one full page", len(offered), h.lifecycleCursor)
	}
	// Contact is not progress, so the refused plays keep their unknown one.
	var recorded int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM playback_session_lifecycle WHERE user_id = $1 AND activity_at IS NOT NULL`,
		account).Scan(&recorded); err != nil || recorded != 0 {
		t.Fatalf("recorded progress for %d refused plays, %v; want none", recorded, err)
	}
	if _, err := pool.Exec(ctx, `UPDATE playback_session_lifecycle SET updated_at = NOW() - interval '30 minutes'
		WHERE user_id = $1 AND session_id <> $2`, account, abandoned); err != nil {
		t.Fatal(err)
	}
	clear(offered)
	h.sweepLifecycle(ctx, pool, now)
	if !offered[abandoned] || h.lifecycleCursor != "" {
		t.Fatalf("second sweep offered %v, next page after %q; want the abandoned play, then a fresh start", offered, h.lifecycleCursor)
	}
}

// TestLifecycleSweepBacksOffFailedEndsDB pins what the sweep does when a
// session's history write fails: the session stays live so a later sweep
// can still record it, but waits a grace before the next try, so a hundred
// ends that keep failing neither retry every sweep nor take the abandoned
// session's place in a page.
func TestLifecycleSweepBacksOffFailedEndsDB(t *testing.T) {
	ctx, pool, account := lifecycleTestDB(t)
	file := lifecycleTestFile(t, ctx, pool)
	insert := func(id string, idle time.Duration) string {
		t.Helper()
		if _, err := pool.Exec(ctx, `INSERT INTO playback_session_lifecycle
			(session_id, frontend, state, seq, user_id, profile_id, media_file_id, requested_media_file_id, started_at, updated_at)
			VALUES ($1, 'native', 'playing', nextval('playback_session_lifecycle_seq'), $2, 'p-1', $3, $3, NOW() - interval '3 hours', $4)`,
			id, account, file, time.Now().Add(-idle)); err != nil {
			t.Fatal(err)
		}
		return id
	}
	failing := map[string]bool{}
	for range lifecycleSweepBatch {
		failing[insert("00000000"+uuid.NewString()[8:], 2*time.Hour)] = true
	}
	abandoned := insert("ffffffff"+uuid.NewString()[8:], time.Hour)
	h := newKeyedPlaybackHandler(playback.NewSessionManager(0, 0))
	h.AdminStore = failingEndAdminStore{NewPGPlaybackAdminStore(pool, nil)}
	h.fileResolver = testPlaybackFileResolver{file: &models.MediaFile{ID: file, Duration: 3600}}
	now := time.Now()
	h.sweepLifecycle(ctx, pool, now)
	candidates, err := loadLifecycleCandidates(ctx, pool, now, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(candidates) == 0 || candidates[0].sessionID != abandoned || failing[candidates[0].sessionID] {
		t.Fatalf("first candidate after the sweep = %+v, want the abandoned session %s", candidates, abandoned)
	}
	var live int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM playback_session_lifecycle WHERE user_id = $1 AND state = 'playing'`,
		account).Scan(&live); err != nil {
		t.Fatal(err)
	}
	if live != len(failing)+1 {
		t.Fatalf("%d sessions still live, want all %d kept for a later retry", live, len(failing)+1)
	}
}

// failingEndAdminStore is the Postgres admin store whose end write always
// fails, as a NOT NULL violation does.
type failingEndAdminStore struct{ *PGPlaybackAdminStore }

func (failingEndAdminStore) RecordEnd(context.Context, AdminPlaybackHistoryEntry, string) (LifecycleTransition, bool, error) {
	return LifecycleTransition{}, false, errors.New("null value in column violates not-null constraint")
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

// TestLifecycleSweepEndsReportedPlaysDB pins how an Audiobookshelf play a
// client only reports through its local session is listed and ended, with
// no server holding it: Activity lists it from its start row at the row's
// position; once reports stop for the reported grace the sweep closes its
// row and records history with its position and the listening its reports
// credited; a report landing after the sweep looked keeps the play going.
func TestLifecycleSweepEndsReportedPlaysDB(t *testing.T) {
	ctx, pool, account := lifecycleTestDB(t)
	file := lifecycleTestFile(t, ctx, pool)
	book := "lc-book-" + uuid.NewString()
	if _, err := pool.Exec(ctx, `INSERT INTO media_items(content_id,type,title) VALUES($1,'audiobook','Book')`, book); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM admin_playback_history WHERE user_id=$1`, account)
		_, _ = pool.Exec(context.Background(), `DELETE FROM abs_playback_sessions WHERE user_id=$1`, account)
		_, _ = pool.Exec(context.Background(), `DELETE FROM playback_session_lifecycle WHERE user_id=$1`, account)
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id=$1`, book)
	})
	silent := insertReportedPlay(t, ctx, pool, account, file, book, 2*time.Minute)
	live := insertReportedPlay(t, ctx, pool, account, file, book, 10*time.Second)

	admin := &AdminHandler{pool: pool}
	listed := func() map[string]AdminPlaybackSessionView {
		t.Helper()
		rows, err := admin.ReadAdminPlaybackSessions(ctx, PlaybackSessionsQuery{UserID: account}, "", 50)
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]AdminPlaybackSessionView{}
		for _, row := range rows {
			got[row.SessionID] = row
		}
		return got
	}
	if row, ok := listed()[live]; !ok || row.PositionSeconds != 600 || row.ClientName != "Plappa" {
		t.Fatalf("live reported play = %+v (listed %v), want its start row at 600 s", row, ok)
	}

	h := NewPlaybackHandler(playback.NewSessionManager(0, 0))
	h.AdminStore = NewPGPlaybackAdminStore(pool, nil)
	h.fileResolver = testPlaybackFileResolver{file: &models.MediaFile{ID: file, Duration: 3600}}

	// A report that lands after the sweep read the silent play keeps it.
	candidates, err := loadLifecycleCandidates(ctx, pool, time.Now(), "")
	if err != nil {
		t.Fatal(err)
	}
	var stale *lifecycleCandidate
	for i := range candidates {
		if candidates[i].sessionID == live {
			t.Fatal("a reported play still reporting was selected")
		}
		if candidates[i].sessionID == silent {
			stale = &candidates[i]
		}
	}
	if stale == nil || !stale.reported || !stale.reportedOpen {
		t.Fatalf("silent reported play not selected as one: %+v", candidates)
	}
	if _, err := pool.Exec(ctx, `UPDATE abs_playback_sessions SET last_sync_at = NOW() WHERE id = $1`, silent); err != nil {
		t.Fatal(err)
	}
	h.endReportedPlay(ctx, pool, *stale, time.Now())
	var state string
	if err := pool.QueryRow(ctx, `SELECT state FROM playback_session_lifecycle WHERE session_id = $1`, silent).Scan(&state); err != nil || state != LifecyclePlaying {
		t.Fatalf("play with a late report: state %q, %v; want still playing", state, err)
	}

	// Silent past the grace: the sweep ends it.
	if _, err := pool.Exec(ctx, `UPDATE abs_playback_sessions SET last_sync_at = NOW() - interval '2 minutes' WHERE id = $1`, silent); err != nil {
		t.Fatal(err)
	}
	h.sweepLifecycle(ctx, pool, time.Now())
	var closed bool
	var watched, played, start float64
	var reason string
	if err := pool.QueryRow(ctx, `SELECT s.closed_at IS NOT NULL, h.watched_seconds, h.played_seconds, h.start_position_seconds, h.end_reason
		FROM abs_playback_sessions s JOIN admin_playback_history h ON h.session_id = s.id WHERE s.id = $1`, silent).
		Scan(&closed, &watched, &played, &start, &reason); err != nil {
		t.Fatalf("ended reported play has no history row: %v", err)
	}
	// It began at 100 s and seeked: the start is not 600 less 300 listened.
	if !closed || watched != 600 || played != 300 || start != 100 || reason != string(PlaybackEndExpired) {
		t.Fatalf("ended play: closed %v, watched %v, played %v, start %v, reason %q; want closed, 600, 300, 100, expired",
			closed, watched, played, start, reason)
	}
	got := listed()
	if _, ok := got[silent]; ok {
		t.Error("an ended reported play is still listed")
	}
	if _, ok := got[live]; !ok {
		t.Error("the sweep ended a reported play still reporting")
	}
}

// insertReportedPlay stores an open Audiobookshelf reported play that began
// ten minutes ago, last reported lastReport ago, and its lifecycle start.
func insertReportedPlay(t *testing.T, ctx context.Context, pool *pgxpool.Pool, account, file int, book string, lastReport time.Duration) string {
	t.Helper()
	id := uuid.NewString()
	if _, err := pool.Exec(ctx, `INSERT INTO abs_playback_sessions
		(id, user_id, profile_id, content_id, media_file_id, started_at, last_sync_at,
		 time_listening_seconds, current_position_seconds, client_session_id)
		VALUES ($1, $2, 'p-1', $3, $4, NOW() - interval '10 minutes', $5, 300, 600, $6)`,
		id, account, book, file, time.Now().Add(-lastReport), "local-"+id); err != nil {
		t.Fatal(err)
	}
	facts, _ := json.Marshal(map[string]any{
		"session_id": id, "user_id": account, "profile_id": "p-1", "media_file_id": file,
		"play_method": "direct_play", "started_at": time.Now().Add(-10 * time.Minute).UTC(), "client_name": "Plappa",
		"position_seconds": 100,
	})
	if _, err := pool.Exec(ctx, `INSERT INTO playback_session_lifecycle
		(session_id, frontend, state, seq, user_id, profile_id, media_file_id, requested_media_file_id, started_at, updated_at, start_facts)
		VALUES ($1, 'abs', 'playing', nextval('playback_session_lifecycle_seq'), $2, 'p-1', $3, $3,
		 NOW() - interval '10 minutes', NOW() - interval '10 minutes', $4::jsonb)`, id, account, file, string(facts)); err != nil {
		t.Fatal(err)
	}
	return id
}

// TestEpisodeLiveRowNamesItAsHistoryDB pins that a live row and the history
// entry its play leaves describe an episode the same way: monitors match the
// two by these fields.
func TestEpisodeLiveRowNamesItAsHistoryDB(t *testing.T) {
	ctx, pool, account := lifecycleTestDB(t)
	file := lifecycleTestFile(t, ctx, pool)
	series, episode, session := "lc-series-"+uuid.NewString(), "lc-episode-"+uuid.NewString(), uuid.NewString()
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM admin_playback_history WHERE user_id=$1`, account)
		_, _ = pool.Exec(context.Background(), `DELETE FROM episodes WHERE content_id=$1`, episode)
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id=$1`, series)
	})
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO media_items(content_id,type,title) VALUES($1,'series','Example Show')`, []any{series}},
		{`INSERT INTO episodes(content_id,series_id,season_number,episode_number,title) VALUES($1,$2,1,3,'Pilot')`, []any{episode, series}},
		{`UPDATE media_files SET content_id=$1, episode_id=$2 WHERE id=$3`, []any{series, episode, file}},
		{`INSERT INTO playback_sessions_sync (session_id, user_id, profile_id, media_file_id, play_method, reporting_node, started_at, updated_at, last_sync_at, is_paused)
			VALUES ($1, $2, 'p-1', $3, 'transcode', 'node-1', NOW(), NOW(), NOW(), FALSE)`, []any{session, account, file}},
		{`INSERT INTO admin_playback_history(session_id,user_id,profile_id,media_item_id,media_file_id,play_method,started_at,ended_at,watched_seconds)
			VALUES($1,$2,'p-1',$3,$4,'transcode',NOW(),NOW(),60)`, []any{session, account, episode, file}},
	} {
		if _, err := pool.Exec(ctx, q.sql, q.args...); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	admin := &AdminHandler{pool: pool}
	rows, err := admin.ReadAdminPlaybackSessions(ctx, PlaybackSessionsQuery{UserID: account}, "", 10)
	if err != nil || len(rows) != 1 {
		t.Fatalf("live rows = %+v, %v; want one", rows, err)
	}
	history, err := admin.ReadAdminPlaybackHistoryEntry(ctx, session)
	if err != nil || history == nil {
		t.Fatalf("history entry = %+v, %v", history, err)
	}
	live := rows[0]
	got := [4]string{live.MediaItemID, live.MediaTitle, live.MediaType, live.SeriesTitle}
	want := [4]string{history.MediaItemID, history.MediaTitle, history.MediaType, history.SeriesTitle}
	if got != want || want != [4]string{episode, "Pilot", "episode", "Example Show"} {
		t.Fatalf("live naming %q, history %q; want both %q", got, want, [4]string{episode, "Pilot", "episode", "Example Show"})
	}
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

func TestLifecycleSweepRecoversExpiryWithoutSampleDB(t *testing.T) {
	ctx, pool, account := lifecycleTestDB(t)
	file := lifecycleTestFile(t, ctx, pool)
	plans := planstore.NewPostgres(pool)
	session := uuid.NewString()
	seedAbandonedNativePlay(t, ctx, pool, plans, account, file, session, 0, false)
	// The play started past the watched threshold and never reported.
	h := newKeyedPlaybackHandler(playback.NewSessionManager(0, 0), testPlaybackFileResolver{file: &models.MediaFile{ID: file, ContentID: "movie", Duration: 950}})
	h.PlanStoreV3 = plans
	admin := NewPGPlaybackAdminStore(pool, nil)
	h.AdminStore = failingEndAdminStore{admin}
	h.sweepLifecycle(ctx, pool, time.Now())
	h.AdminStore = admin
	h.sweepLifecycle(ctx, pool, time.Now())
	var completed bool
	if err := pool.QueryRow(ctx, `SELECT completed FROM admin_playback_history WHERE session_id=$1`, session).Scan(&completed); err != nil || completed {
		t.Fatalf("recovered admin completion = %v, %v; want incomplete", completed, err)
	}
}

// TestPlaybackProgressStatementBudgetDB pins what one progress report costs.
// Every player sends one every few seconds, so it is the most frequent write
// the server has: one read of the attempt, one locked write of the sample and
// one of the resume point.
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
	report := func(sequence int64, position float64, paused bool) {
		t.Helper()
		view, err := h.ApplyProgressV2(ctx, caller, session.ID, PlaybackProgressCommand{Sequence: sequence, Position: position, IsPaused: paused})
		if err != nil || view.Outcome != PlaybackOutcomeApplied {
			t.Fatalf("report %d = %+v, %v", sequence, view, err)
		}
		if statements := counter.reset(); statements > 5 {
			t.Fatalf("report %d sent %d statements, want at most 5", sequence, statements)
		}
	}
	report(1, 600, false)
	report(2, 1200, true)
	report(3, 1200, true) // a paused client repeats its position
	if _, err := pool.Exec(ctx, `UPDATE playback_v3_attempts
		SET normalized_request = jsonb_set(normalized_request, '{multipart_start}', '{"part_index":1,"hold_until_seconds":3000}')
		WHERE session_id = $1::uuid`, session.ID); err != nil {
		t.Fatal(err)
	}
	report(4, 1300, false) // below the place its start protects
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
