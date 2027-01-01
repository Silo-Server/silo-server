package main

import (
	"context"
	"os"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/worker"
)

// TestSyncedSessionKeepsItsPlaysOriginDB pins the label's way from a session
// the session manager started to the shared row every replica and the admin
// views read. A play started with origin tv is synced as a TV play. A row
// first synced by a copy that did not know the origin is a TV play after the
// next sync from the copy that does, so one stale copy does not turn it into
// a library play for as long as it lasts.
func TestSyncedSessionKeepsItsPlaysOriginDB(t *testing.T) {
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
	if err := pool.QueryRow(ctx, `INSERT INTO users(username,role) VALUES($1,'user') RETURNING id`, "sync-origin-"+uuid.NewString()).Scan(&account); err != nil {
		t.Fatal(err)
	}
	node := "sync-origin-node-" + uuid.NewString()
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM playback_sessions_sync WHERE reporting_node=$1`, node)
		_, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id=$1`, account)
	})

	manager := playback.NewSessionManager(0, 0)
	start := func(origin string) *playback.Session {
		t.Helper()
		startCtx := playback.WithClientInfo(ctx, playback.ClientInfo{Origin: origin})
		session, err := manager.StartSessionWithContext(startCtx, account, "p-1", 0, playback.PlayDirect, false)
		if err != nil {
			t.Fatal(err)
		}
		return session
	}
	fresh, resynced, plain := start("tv"), start("tv"), start("")

	reconciler := worker.NewReconciler(pool, node, nil)
	// A copy of the second play that lost the label reaches the row first.
	unlabelled := *resynced
	unlabelled.Origin = ""
	if err := reconciler.ReconcileNodeSessions(ctx, node, buildLiveSessionSyncs([]*playback.Session{&unlabelled}, node)); err != nil {
		t.Fatalf("first sync: %v", err)
	}
	if err := reconciler.ReconcileNodeSessions(ctx, node, buildLiveSessionSyncs(manager.AllSessions(), node)); err != nil {
		t.Fatalf("second sync: %v", err)
	}

	store := handlers.NewPGPlaybackAdminStore(pool, nil)
	for name, c := range map[string]struct {
		session *playback.Session
		want    string
	}{
		"a TV play synced for the first time":       {fresh, "tv"},
		"a TV play first synced without its origin": {resynced, "tv"},
		"a play that named no origin":               {plain, ""},
	} {
		live, err := store.LiveSession(ctx, c.session.ID)
		if err != nil || live.Origin != c.want {
			t.Errorf("%s: the shared row reads %+v, %v; want origin %q", name, live, err, c.want)
		}
	}
}
