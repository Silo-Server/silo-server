package worker

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestReconcilerStopCancelsLockedSessionSyncDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	config, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	config.MaxConns = 3 // Lock holder, reconciler, and lock observer.
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	var account int
	if err := pool.QueryRow(ctx, `INSERT INTO users(username,role) VALUES($1,'user') RETURNING id`, "sync-lock-"+uuid.NewString()).Scan(&account); err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id=$1`, account) }()
	lock, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Rollback(context.Background()) }()
	if _, err := lock.Exec(ctx, `SELECT id FROM users WHERE id=$1 FOR UPDATE`, account); err != nil {
		t.Fatal(err)
	}

	r := NewReconciler(pool, "sync-lock-"+uuid.NewString(), func() []SessionSync {
		return []SessionSync{{UserID: account}}
	})
	syncDone := make(chan error, 1)
	go func() { syncDone <- r.SyncNow(context.Background()) }()

	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		var blocked bool
		if err := pool.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM pg_stat_activity
				WHERE datname = current_database() AND $1 = ANY(pg_blocking_pids(pid))
			)`, lock.Conn().PgConn().PID()).Scan(&blocked); err != nil {
			t.Fatalf("waiting for session sync to reach the row lock: %v", err)
		}
		if blocked {
			break
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			t.Fatal("session sync did not reach the row lock")
		}
	}

	stopped := make(chan struct{})
	go func() {
		r.Stop()
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-ctx.Done():
		t.Fatal("Stop did not return while the row lock was held")
	}
	if err := <-syncDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("SyncNow returned %v, want context.Canceled", err)
	}
}

// TestSessionSyncRowJSONMatchesTheSyncedRowDB pins that a session rendered by
// SessionSyncRowJSON reads back, through jsonb_populate_record, as exactly
// the row a sync stores for it, so a lifecycle event built from the rendered
// row shows what the live list shows.
func TestSessionSyncRowJSONMatchesTheSyncedRowDB(t *testing.T) {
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
	if err := pool.QueryRow(ctx, `INSERT INTO users(username,role) VALUES($1,'user') RETURNING id`, "sync-row-"+uuid.NewString()).Scan(&account); err != nil {
		t.Fatal(err)
	}
	node := "sync-row-node-" + uuid.NewString()
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM playback_sessions_sync WHERE reporting_node=$1`, node)
		_, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id=$1`, account)
	})
	provider := "lan"
	now := time.Now().UTC().Truncate(time.Microsecond)
	session := SessionSync{
		SessionID: uuid.NewString(), UserID: account, ProfileID: "p-1", MediaFileID: 7, RequestedMediaFileID: 8,
		PlayMethod: "transcode", PlanID: "plan-1", StartedAt: now.Add(-time.Hour), UpdatedAt: now, ClientIP: "203.0.113.9",
		StreamLocation: "remote", ClientName: "Silo", ClientVersion: "2.0", ClientBuild: "42", ClientChannel: "beta",
		ClientUserAgent: "ua", AudioTrackIndex: 1, TranscodeAudio: true, StreamBitrateKbps: 8000,
		TranscodeNodeURL: "http://node", TargetResolution: "1080p", TargetVideoCodec: "h264", TargetAudioCodec: "aac",
		TargetAudioChannels: 2, TargetBitrateKbps: 6000, TranscodeHWAccel: "qsv", ToneMapMode: "zscale",
		RoutingNetworkProvider: &provider, RoutingWorkload: "transcode", RoutingExecution: "node",
		RoutingExecutionNodeID: 3, RoutingExecutionNodeURL: "http://node", RoutingEgress: "proxy",
		RoutingEgressNodeID: 4, RoutingEgressNodeURL: "http://proxy", PositionSeconds: 812.5, IsPaused: true,
		HasWebSocket: true, IsJellyfinCompat: true, OutputContainer: "fmp4", OutputProtocol: "hls",
		DeviceID: "tv-1", DevicePlatform: "tvOS",
	}
	reconciler := NewReconciler(pool, node, nil)
	if err := reconciler.ReconcileNodeSessions(ctx, node, []SessionSync{session}); err != nil {
		t.Fatal(err)
	}
	rendered, err := SessionSyncRowJSON(session, node)
	if err != nil {
		t.Fatal(err)
	}
	var stored, read string
	if err := pool.QueryRow(ctx, `
		SELECT (to_jsonb(s) - 'last_sync_at')::text,
		       (to_jsonb(jsonb_populate_record(NULL::playback_sessions_sync, $2::jsonb)) - 'last_sync_at')::text
		FROM playback_sessions_sync s WHERE s.session_id = $1`, session.SessionID, string(rendered)).Scan(&stored, &read); err != nil {
		t.Fatal(err)
	}
	if stored != read {
		t.Fatalf("rendered row differs from the synced row:\nsynced   %s\nrendered %s", stored, read)
	}
}

// TestSaveWatchKeepsTheLatestMeasurementDB pins that a save covers every live
// session given, and that neither an older measurement, from a copy that
// stopped receiving reports, nor one for a stopped session is saved.
func TestSaveWatchKeepsTheLatestMeasurementDB(t *testing.T) {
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
	if err := pool.QueryRow(ctx, `INSERT INTO users(username,role) VALUES($1,'user') RETURNING id`, "save-watch-"+uuid.NewString()).Scan(&account); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id=$1`, account) })
	older, newer := `{"until": "2026-01-01T00:00:00Z"}`, `{"until": "2026-01-01T00:01:00Z"}`
	var sessions []SessionSync
	var want []string
	for _, row := range []struct {
		state, saved, offered, want string
	}{
		{"playing", "", older, older},
		{"playing", older, newer, newer},
		{"paused", newer, older, newer},
		{"stopped", older, newer, older},
	} {
		id := uuid.NewString()
		if _, err := pool.Exec(ctx, `INSERT INTO playback_session_lifecycle
			(session_id, frontend, state, seq, user_id, profile_id, media_file_id, requested_media_file_id, started_at, watch, end_reason)
			VALUES ($1, 'native', $2, nextval('playback_session_lifecycle_seq'), $3, 'p-1', 1, 1, NOW(), NULLIF($4, '')::jsonb,
				CASE WHEN $2 = 'stopped' THEN 'stopped' END)`,
			id, row.state, account, row.saved); err != nil {
			t.Fatal(err)
		}
		sessions = append(sessions, SessionSync{SessionID: id, Watch: []byte(row.offered)})
		want = append(want, row.want)
	}
	if err := NewReconciler(pool, "save-watch", nil).saveWatch(ctx, sessions); err != nil {
		t.Fatal(err)
	}
	for i, session := range sessions {
		var got string
		if err := pool.QueryRow(ctx, `SELECT watch::text FROM playback_session_lifecycle WHERE session_id=$1`, session.SessionID).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != want[i] {
			t.Errorf("session %d watch = %s, want %s", i, got, want[i])
		}
	}
}
