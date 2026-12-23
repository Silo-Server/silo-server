package worker

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/buildinfo"
)

// HeartbeatWriter periodically upserts a row in node_heartbeats to signal
// this node is alive. All node types (integrated, api, proxy, transcode)
// should run a HeartbeatWriter.
type HeartbeatWriter struct {
	pool     *pgxpool.Pool
	nodeID   string
	nodeType string
	nodeURL  string
	interval time.Duration
	stop     chan struct{}
	stopOnce sync.Once
	loop     sync.WaitGroup
}

// NewHeartbeatWriter creates a HeartbeatWriter for the given node identity.
func NewHeartbeatWriter(pool *pgxpool.Pool, nodeID, nodeType, nodeURL string) *HeartbeatWriter {
	return &HeartbeatWriter{
		pool:     pool,
		nodeID:   nodeID,
		nodeType: nodeType,
		nodeURL:  nodeURL,
		interval: 15 * time.Second,
		stop:     make(chan struct{}),
	}
}

// unknownBuildRevision is written for a build that carries no VCS revision, so
// every build of this code writes a non-empty value: an empty build_revision
// means a node that predates the column.
const unknownBuildRevision = "unknown"

// buildRevision is the revision this node's binary was built from.
func buildRevision() string {
	if revision := buildinfo.Current().Revision; revision != "" {
		return revision
	}
	return unknownBuildRevision
}

// Beat performs a single heartbeat upsert.
func (hw *HeartbeatWriter) Beat(ctx context.Context) error {
	_, err := hw.pool.Exec(ctx, `
		INSERT INTO node_heartbeats (node_id, node_type, node_url, build_revision, updated_at)
		VALUES ($1, $2, $3, $4, NOW())
		ON CONFLICT (node_id) DO UPDATE SET
			node_type      = EXCLUDED.node_type,
			node_url       = EXCLUDED.node_url,
			build_revision = EXCLUDED.build_revision,
			updated_at     = NOW()
	`, hw.nodeID, hw.nodeType, hw.nodeURL, buildRevision())
	if err != nil {
		return fmt.Errorf("heartbeat upsert: %w", err)
	}
	return nil
}

// Start begins the background heartbeat loop. Runs until Stop is called.
func (hw *HeartbeatWriter) Start() {
	hw.loop.Go(func() {
		// Beat immediately on start so the node is visible right away.
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		if err := hw.Beat(ctx); err != nil {
			slog.Error("initial heartbeat failed", "error", err, "node", hw.nodeID)
		}
		cancel()

		ticker := time.NewTicker(hw.interval)
		defer ticker.Stop()

		for {
			select {
			case <-hw.stop:
				return
			case <-ticker.C:
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				if err := hw.Beat(ctx); err != nil {
					slog.Error("heartbeat failed", "error", err, "node", hw.nodeID)
				}
				cancel()
			}
		}
	})
}

// Stop waits for the heartbeat loop and any in-flight heartbeat to finish.
func (hw *HeartbeatWriter) Stop() {
	hw.stopOnce.Do(func() {
		close(hw.stop)
	})
	hw.loop.Wait()
}

// CleanupSelf removes this node's heartbeat row and all its sessions from
// playback_sessions_sync. Call during graceful shutdown.
func (hw *HeartbeatWriter) CleanupSelf(ctx context.Context) error {
	_, err := hw.pool.Exec(ctx, `
		DELETE FROM playback_sessions_sync WHERE reporting_node = $1
	`, hw.nodeID)
	if err != nil {
		return fmt.Errorf("deleting sessions for node %s: %w", hw.nodeID, err)
	}

	_, err = hw.pool.Exec(ctx, `
		DELETE FROM node_heartbeats WHERE node_id = $1
	`, hw.nodeID)
	if err != nil {
		return fmt.Errorf("deleting heartbeat for node %s: %w", hw.nodeID, err)
	}
	return nil
}
