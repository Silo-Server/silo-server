// Package transferlog keeps a durable record of the media Silo sends outside a
// playback session: direct, managed and compatible downloads, whichever server
// or proxy sent them.
//
// It reads the merged stream telemetry view, so every number is one a server
// measured and nothing here runs while a file is being served.
package transferlog

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"math"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/streamtelemetry"
)

const (
	// recordInterval is how often live transfers are saved. Telemetry keeps a
	// finished transfer for five minutes, so a short one is still seen.
	recordInterval = 30 * time.Second
	// unseenGrace is how long a transfer may be missing from the view before
	// its row closes, so one skipped view does not end a live transfer. A
	// transfer that comes back later reopens its row.
	unseenGrace = 2 * time.Minute
	// retention is how long finished transfers are kept.
	retention = 90 * 24 * time.Hour
	// cleanupInterval and cleanupBatch keep each delete short.
	cleanupInterval = time.Hour
	cleanupBatch    = 5000
	// recordLock lets one server record at a time ("SILOXFER").
	recordLock int64 = 0x53494C4F58464552
)

// View is the merged telemetry view (*streamtelemetry.ViewCache).
type View interface {
	View(ctx context.Context) (streamtelemetry.GlobalMonitoringView, streamtelemetry.ViewCacheStatus)
}

// Recorder saves the view's transfers to media_transfers.
type Recorder struct {
	pool *pgxpool.Pool
	view View
}

// NewRecorder returns a Recorder over view.
func NewRecorder(pool *pgxpool.Pool, view View) *Recorder {
	return &Recorder{pool: pool, view: view}
}

// Start records until ctx ends. Every API server runs it; one of them records
// each round.
func (r *Recorder) Start(ctx context.Context) {
	go every(ctx, recordInterval, func(ctx context.Context) {
		if err := r.recordView(ctx); err != nil && ctx.Err() == nil {
			slog.WarnContext(ctx, "could not record media transfers", "component", "transferlog", "error", err)
		}
	})
}

// StartCleanup deletes transfers past their retention until ctx ends. It does
// not depend on a Recorder: rows hold client addresses, and must still go once
// telemetry is turned off.
func StartCleanup(ctx context.Context, pool *pgxpool.Pool) {
	go every(ctx, cleanupInterval, func(ctx context.Context) {
		if err := cleanup(ctx, pool); err != nil && ctx.Err() == nil {
			slog.WarnContext(ctx, "could not delete old media transfers", "component", "transferlog", "error", err)
		}
	})
}

func every(ctx context.Context, interval time.Duration, run func(context.Context)) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			roundCtx, cancel := context.WithTimeout(ctx, min(interval, time.Minute))
			run(roundCtx)
			cancel()
		}
	}
}

func cleanup(ctx context.Context, pool *pgxpool.Pool) error {
	for {
		tag, err := pool.Exec(ctx, `DELETE FROM media_transfers WHERE id IN (
			SELECT id FROM media_transfers WHERE ended_at < now() - $1::interval LIMIT $2)`, retention, cleanupBatch)
		if err != nil || tag.RowsAffected() < cleanupBatch {
			return err
		}
	}
}

func (r *Recorder) recordView(ctx context.Context) error {
	view, status := r.view.View(ctx)
	// A stale view would keep finished transfers alive and hide new ones.
	// The next round catches up, because the counts are cumulative.
	if !status.Available || status.Stale {
		return nil
	}
	return pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		// Servers tick at different times, so the lock alone would let each
		// of them save every round.
		var due bool
		if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock($1) AND NOT EXISTS (
			SELECT 1 FROM media_transfers WHERE ended_at IS NULL AND seen_at > now() - $2::interval)`,
			recordLock, recordInterval/2).Scan(&due); err != nil {
			return fmt.Errorf("claim round: %w", err)
		}
		if !due {
			return nil
		}
		return save(ctx, tx, view.Transfers)
	})
}

// Flush saves this server's own last counts. A server calls it once it serves
// nothing more and before it leaves the merged view, which takes the counts
// since the last round with it.
func (r *Recorder) Flush(ctx context.Context, last streamtelemetry.Snapshot) error {
	publisher := streamtelemetry.PublisherRef{PublisherID: last.PublisherID, NodeID: last.NodeID}
	transfers := make([]streamtelemetry.GlobalTransferView, 0, len(last.Transfers))
	for _, t := range last.Transfers {
		transfers = append(transfers, streamtelemetry.GlobalTransferView{TransferView: t, Publisher: publisher})
	}
	return pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, recordLock); err != nil {
			return fmt.Errorf("lock: %w", err)
		}
		return save(ctx, tx, transfers)
	})
}

// save writes transfers and closes the ones that left the view.
func save(ctx context.Context, tx pgx.Tx, transfers []streamtelemetry.GlobalTransferView) error {
	batch := &pgx.Batch{}
	for _, t := range transfers {
		if userID, ok := recordable(t); ok {
			queue(batch, t, userID)
		}
	}
	batch.Queue(`UPDATE media_transfers SET ended_at = COALESCE(last_byte_at, seen_at), open_requests = 0
		WHERE ended_at IS NULL AND seen_at < now() - $1::interval`, unseenGrace)
	if err := tx.SendBatch(ctx, batch).Close(); err != nil {
		return fmt.Errorf("save transfers: %w", err)
	}
	return nil
}

// recordable reports whether t sent an account a media file, and whose it is.
// It leaves out hops between Silo's own nodes, whose bytes the viewer's edge
// already counted, and transfers with no file: bandwidth probes and feeds. A
// node that predates StartedAt is recorded once it is updated: without it, a
// repeated download can't be told from a continued one. Numbers no column
// holds come only from a broken node, and must not fail the whole round.
func recordable(t streamtelemetry.GlobalTransferView) (int, bool) {
	if t.Role != streamtelemetry.RoleViewerEgress || t.BytesAccepted <= 0 || t.StartedAt.IsZero() ||
		t.MediaFileID <= 0 || t.MediaFileID > math.MaxInt32 || t.OpenObservations > math.MaxInt32 ||
		t.Subject.Kind != streamtelemetry.SubjectUser {
		return 0, false
	}
	userID, err := strconv.ParseInt(t.Subject.ID, 10, 32)
	return int(userID), err == nil && userID > 0
}

func queue(batch *pgx.Batch, t streamtelemetry.GlobalTransferView, userID int) {
	// The telemetry id holds NUL separators, which Postgres text refuses.
	sum := sha256.Sum256([]byte(t.ID))
	key := hex.EncodeToString(sum[:])
	var lastByte *time.Time
	if !t.LastByteAccepted.IsZero() {
		lastByte = &t.LastByteAccepted
	}
	batch.Queue(`INSERT INTO media_transfers (publisher_id, transfer_key, started_at, user_id, profile_id, media_file_id,
			content_id, episode_id, file_size, route, node_id, client_ip, client_name, client_version, user_agent,
			device_id, bytes_sent, request_count, open_requests, last_byte_at)
		SELECT $1, $2, $17, u.id, $4, $5, COALESCE(f.content_id, ''), COALESCE(f.episode_id, ''), COALESCE(f.file_size, 0),
			$6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16
		FROM users u LEFT JOIN media_files f ON f.id = $5
		WHERE u.id = $3
		ON CONFLICT (publisher_id, transfer_key, started_at) DO UPDATE SET
			bytes_sent = excluded.bytes_sent, request_count = excluded.request_count,
			open_requests = excluded.open_requests, last_byte_at = excluded.last_byte_at,
			client_ip = excluded.client_ip, client_name = excluded.client_name,
			client_version = excluded.client_version, user_agent = excluded.user_agent,
			device_id = excluded.device_id, seen_at = now(), ended_at = NULL
		-- Counts only grow, so a row that is ahead came from a newer view.
		WHERE excluded.bytes_sent >= media_transfers.bytes_sent AND excluded.request_count >= media_transfers.request_count`,
		t.Publisher.PublisherID, key, userID, t.ProfileID, t.MediaFileID,
		t.Pattern, t.Publisher.NodeID, t.ViewerIP, t.Client.Name, t.Client.Version, t.UserAgent,
		t.DeviceID, t.BytesAccepted, t.RequestCount, t.OpenObservations, lastByte, t.StartedAt)
}
