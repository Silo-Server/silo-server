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
	// its row closes. It outlasts a telemetry outage: closing a row that then
	// comes back would record its bytes twice.
	unseenGrace = 10 * time.Minute
	// retention is how long finished transfers are kept.
	retention = 90 * 24 * time.Hour
	// recordLock lets one server record at a time ("SILOXFER").
	recordLock int64 = 0x53494C4F58464552
)

// closeTransfer ends the live transfers its appended condition selects.
const closeTransfer = `UPDATE media_transfers SET ended_at = COALESCE(last_byte_at, seen_at), open_requests = 0
	WHERE ended_at IS NULL AND `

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

// Start records until ctx ends. Every API server runs it; a lock picks the one
// that records each round.
func (r *Recorder) Start(ctx context.Context) {
	go func() {
		ticker := time.NewTicker(recordInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				roundCtx, cancel := context.WithTimeout(ctx, recordInterval)
				err := r.recordView(roundCtx)
				cancel()
				if err != nil && ctx.Err() == nil {
					slog.WarnContext(ctx, "could not record media transfers", "component", "transferlog", "error", err)
				}
			}
		}
	}()
}

func (r *Recorder) recordView(ctx context.Context) error {
	view, status := r.view.View(ctx)
	// A stale view would keep finished transfers alive and hide new ones.
	// The next round catches up, because the counts are cumulative.
	if !status.Available || status.Stale {
		return nil
	}
	return r.record(ctx, view.Transfers)
}

// record saves one view's transfers. Counts are cumulative per publisher, so
// saving the same view twice changes nothing.
func (r *Recorder) record(ctx context.Context, transfers []streamtelemetry.GlobalTransferView) error {
	return pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		var locked bool
		if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock($1)`, recordLock).Scan(&locked); err != nil {
			return fmt.Errorf("lock: %w", err)
		}
		if !locked {
			return nil
		}
		batch := &pgx.Batch{}
		for _, t := range transfers {
			if userID, ok := recordable(t); ok {
				queue(batch, t, userID)
			}
		}
		batch.Queue(closeTransfer+`seen_at < now() - $1::interval`, unseenGrace)
		batch.Queue(`DELETE FROM media_transfers WHERE ended_at < now() - $1::interval`, retention)
		if err := tx.SendBatch(ctx, batch).Close(); err != nil {
			return fmt.Errorf("save transfers: %w", err)
		}
		return nil
	})
}

// recordable reports whether t sent an account a media file, and whose it is.
// It leaves out hops between Silo's own nodes, whose bytes the viewer's edge
// already counted, and transfers with no file: bandwidth probes and feeds.
func recordable(t streamtelemetry.GlobalTransferView) (int, bool) {
	if t.Role != streamtelemetry.RoleViewerEgress || t.MediaFileID <= 0 || t.BytesAccepted <= 0 ||
		t.Subject.Kind != streamtelemetry.SubjectUser {
		return 0, false
	}
	userID, err := strconv.Atoi(t.Subject.ID)
	return userID, err == nil && userID > 0
}

func queue(batch *pgx.Batch, t streamtelemetry.GlobalTransferView, userID int) {
	// The telemetry id holds NUL separators, which Postgres text refuses.
	sum := sha256.Sum256([]byte(t.ID))
	key := hex.EncodeToString(sum[:])
	var lastByte *time.Time
	if !t.LastByteAccepted.IsZero() {
		lastByte = &t.LastByteAccepted
	}
	// Telemetry forgets a transfer five minutes after its last request, so the
	// same file requested later counts from zero. That is a new transfer.
	batch.Queue(closeTransfer+`publisher_id = $1 AND transfer_key = $2 AND bytes_sent > $3`,
		t.Publisher.PublisherID, key, t.BytesAccepted)
	batch.Queue(`INSERT INTO media_transfers AS m (publisher_id, transfer_key, user_id, profile_id, media_file_id,
			content_id, episode_id, file_size, route, node_id, client_ip, client_name, client_version, user_agent,
			device_id, bytes_sent, request_count, open_requests, last_byte_at)
		SELECT $1, $2, u.id, $4, $5, COALESCE(f.content_id, ''), COALESCE(f.episode_id, ''), COALESCE(f.file_size, 0),
			$6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16
		FROM users u LEFT JOIN media_files f ON f.id = $5
		WHERE u.id = $3
		ON CONFLICT (publisher_id, transfer_key) WHERE ended_at IS NULL DO UPDATE SET
			bytes_sent = excluded.bytes_sent, request_count = excluded.request_count,
			open_requests = excluded.open_requests, last_byte_at = excluded.last_byte_at,
			client_ip = excluded.client_ip, client_name = excluded.client_name,
			client_version = excluded.client_version, user_agent = excluded.user_agent,
			device_id = excluded.device_id, seen_at = now()`,
		t.Publisher.PublisherID, key, userID, t.ProfileID, t.MediaFileID,
		t.Pattern, t.Publisher.NodeID, t.ViewerIP, t.Client.Name, t.Client.Version, t.UserAgent,
		t.DeviceID, t.BytesAccepted, t.RequestCount, t.OpenObservations, lastByte)
}
