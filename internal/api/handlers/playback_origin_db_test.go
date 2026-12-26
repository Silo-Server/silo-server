package handlers

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/worker"
)

// TestPlaybackOriginIsStoredAndReadDB pins the label's way through the
// database. A session that started from a TV channel is synced, listed for
// an administrator, read back as the live row a rebuilt session takes its
// facts from, and finalized into history, with origin tv each time; a later
// finalization that does not know the origin leaves it. A session that named
// no origin stores NULL in both tables and reads as a library play.
func TestPlaybackOriginIsStoredAndReadDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	suffix := uuid.NewString()
	var account int
	if err = pool.QueryRow(ctx, `INSERT INTO users(username,role) VALUES($1,'user') RETURNING id`, "origin-"+suffix).Scan(&account); err != nil {
		t.Fatal(err)
	}
	// Deleting the account cascades to its history; the sync rows go with
	// the node that reported them.
	node := "origin-node-" + suffix
	defer func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM playback_sessions_sync WHERE reporting_node=$1`, node)
		_, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id=$1`, account)
	}()

	started := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
	tv, plain := uuid.NewString(), uuid.NewString()
	sync := func(id, origin string) worker.SessionSync {
		return worker.SessionSync{SessionID: id, UserID: account, ProfileID: "p-1", PlayMethod: "direct_play",
			StartedAt: started, UpdatedAt: started, StreamLocation: "local", Origin: origin}
	}
	if err = worker.NewReconciler(pool, node, nil).ReconcileNodeSessions(ctx, node, []worker.SessionSync{sync(tv, "tv"), sync(plain, "")}); err != nil {
		t.Fatalf("sync sessions: %v", err)
	}

	admin := &AdminHandler{pool: pool}
	rows, err := admin.ReadAdminPlaybackSessions(ctx, PlaybackSessionsQuery{UserID: account}, "", 50)
	if err != nil {
		t.Fatal(err)
	}
	listed := map[string]string{}
	for _, row := range rows {
		listed[row.SessionID] = row.Origin
	}
	if len(listed) != 2 || listed[tv] != "tv" || listed[plain] != "" {
		t.Errorf("listed origins = %v; want tv for the TV session and none for the other", listed)
	}
	store := NewPGPlaybackAdminStore(pool, nil)
	for id, want := range map[string]string{tv: "tv", plain: ""} {
		live, err := store.LiveSession(ctx, id)
		if err != nil || live.Origin != want {
			t.Errorf("live row origin = %v, %v; want %q", live, err, want)
		}
	}

	finalize := func(id, origin, device string, position float64) {
		t.Helper()
		entry := AdminPlaybackHistoryEntry{SessionID: id, UserID: account, ProfileID: "p-1", PlayMethod: "direct_play",
			StartedAt: started.Format(time.RFC3339Nano), EndedAt: started.Add(time.Minute).Format(time.RFC3339Nano),
			EndPositionSeconds: position, Origin: origin, DeviceID: device}
		if err := store.RecordHistory(ctx, entry); err != nil {
			t.Fatal(err)
		}
	}
	finalize(tv, "tv", "", 60)
	// A copy rebuilt without the label finalizes the same play further on,
	// and knows a fact the row lacks, so the row is written again.
	finalize(tv, "", "device-1", 120)
	finalize(plain, "", "", 60)
	for id, want := range map[string]string{tv: "tv", plain: ""} {
		row, err := admin.ReadAdminPlaybackHistoryEntry(ctx, id)
		if err != nil || row == nil || row.Origin != want {
			t.Errorf("history origin = %+v, %v; want %q", row, err, want)
		}
	}
	var stored int
	if err = pool.QueryRow(ctx, `SELECT
		(SELECT COUNT(*) FROM admin_playback_history WHERE session_id = $1 AND origin IS NULL) +
		(SELECT COUNT(*) FROM playback_sessions_sync WHERE session_id = $1 AND origin IS NULL)`, plain).Scan(&stored); err != nil || stored != 2 {
		t.Errorf("a play that named no origin stores NULL in %d of 2 tables (%v)", stored, err)
	}
}
