package worker

import (
	"context"
	"os"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/buildinfo"
)

// TestHeartbeatWritesBuildRevisionDB pins that every heartbeat names the build
// that wrote it, also for a build with no VCS revision: the one-time requeue of
// refused local artwork reads an empty build_revision as a node still running
// code from before the column, and waits for it.
func TestHeartbeatWritesBuildRevisionDB(t *testing.T) {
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
	node := "heartbeat-revision-" + uuid.NewString()
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM node_heartbeats WHERE node_id = $1`, node)
	})

	// A row an older build wrote has no revision; this build's beat fills it.
	if _, err := pool.Exec(ctx, `INSERT INTO node_heartbeats (node_id, node_type) VALUES ($1, 'integrated')`, node); err != nil {
		t.Fatal(err)
	}
	if err := NewHeartbeatWriter(pool, node, "integrated", "http://node").Beat(ctx); err != nil {
		t.Fatal(err)
	}
	var revision *string
	if err := pool.QueryRow(ctx, `SELECT build_revision FROM node_heartbeats WHERE node_id = $1`, node).Scan(&revision); err != nil {
		t.Fatal(err)
	}
	if revision == nil || *revision == "" {
		t.Fatalf("build_revision = %v after a beat, want a build name", revision)
	}
	if want := buildinfo.Current().Revision; want != "" && *revision != want {
		t.Fatalf("build_revision = %q, want the build's revision %q", *revision, want)
	}
}
