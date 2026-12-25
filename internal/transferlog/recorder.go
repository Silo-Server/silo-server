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
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/streamtelemetry"
)

const (
	// recordInterval is how often live transfers are saved. Telemetry keeps a
	// finished transfer for five minutes, so a short one is still seen.
	recordInterval = 30 * time.Second
	// saveBatch bounds the rows one transaction holds, so a server that is
	// shutting down never waits long for one that is saving a full view.
	saveBatch = 500
	// maintainInterval is how often transfers are closed and old ones deleted.
	maintainInterval = time.Minute
	// unseenGrace is how long a transfer may go unsaved before its row closes,
	// so one skipped round does not end a live transfer. A transfer that comes
	// back later reopens its row.
	unseenGrace = 2 * time.Minute
	// retention is how long finished transfers are kept.
	retention = 90 * 24 * time.Hour
	// maxPerAccount bounds the finished rows one account can fill the table
	// with, by reading a byte of every file it can see over and over.
	maxPerAccount = 20_000
	trimInterval  = 10 * time.Minute
	// maintainBatch keeps each closing and deleting statement short.
	maintainBatch = 5000
)

// View is the merged telemetry view (*streamtelemetry.ViewCache).
type View interface {
	View(ctx context.Context) (streamtelemetry.GlobalMonitoringView, streamtelemetry.ViewCacheStatus)
}

// Recorder saves the view's transfers to media_transfers.
type Recorder struct {
	pool *pgxpool.Pool
	view View

	mu sync.Mutex
	// saved is what the last round saved, so that a round writes only the
	// transfers that moved: telemetry keeps a finished one for minutes.
	saved map[transferID]savedCounts
}

type transferID struct {
	publisher streamtelemetry.PublisherRef
	id        string
	started   time.Time
}

type savedCounts struct {
	bytes, requests int64
	open            int
	at              time.Time
}

// NewRecorder returns a Recorder over view.
func NewRecorder(pool *pgxpool.Pool, view View) *Recorder {
	return &Recorder{pool: pool, view: view}
}

// Start records until ctx ends. Every API server runs it.
func (r *Recorder) Start(ctx context.Context) {
	go every(ctx, recordInterval, "record", r.recordView)
}

// StartMaintenance closes transfers nothing saves any more and deletes the ones
// past their retention, until ctx ends. It does not depend on a Recorder: rows
// hold client addresses, and must still go once telemetry is turned off.
func StartMaintenance(ctx context.Context, pool *pgxpool.Pool) {
	go every(ctx, maintainInterval, "maintain", func(ctx context.Context) error {
		return maintain(ctx, pool)
	})
	go every(ctx, trimInterval, "trim", func(ctx context.Context) error {
		return trim(ctx, pool, maxPerAccount)
	})
}

func every(ctx context.Context, interval time.Duration, job string, run func(context.Context) error) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			roundCtx, cancel := context.WithTimeout(ctx, interval)
			err := run(roundCtx)
			cancel()
			// Only a stopping server is silent: a round that runs out of time
			// is one that recorded less than it should.
			if err != nil && ctx.Err() == nil {
				slog.WarnContext(ctx, "media transfer record job failed", "component", "transferlog", "job", job, "error", err)
			}
		}
	}
}

// maintain runs on every server at once, so it passes over rows another server
// is saving, closing or deleting.
func maintain(ctx context.Context, pool *pgxpool.Pool) error {
	if err := inBatches(ctx, pool, `UPDATE media_transfers SET ended_at = COALESCE(last_byte_at, seen_at), open_requests = 0
		WHERE id IN (SELECT id FROM media_transfers WHERE ended_at IS NULL AND seen_at < now() - $1::interval
			LIMIT $2 FOR UPDATE SKIP LOCKED)`, unseenGrace); err != nil {
		return fmt.Errorf("close transfers: %w", err)
	}
	if err := inBatches(ctx, pool, `DELETE FROM media_transfers
		WHERE id IN (SELECT id FROM media_transfers WHERE ended_at < now() - $1::interval
			LIMIT $2 FOR UPDATE SKIP LOCKED)`, retention); err != nil {
		return fmt.Errorf("delete old transfers: %w", err)
	}
	return nil
}

// trim deletes an account's finished rows beyond perAccount, those that sent
// the least first: a flood of tiny reads must not push out the transfers that
// sent whole files.
func trim(ctx context.Context, pool *pgxpool.Pool, perAccount int) error {
	if err := inBatches(ctx, pool, `DELETE FROM media_transfers
		WHERE id IN (SELECT id FROM media_transfers WHERE id IN (
				SELECT id FROM (
					SELECT id, row_number() OVER (PARTITION BY user_id ORDER BY bytes_sent DESC, id DESC) AS place
					FROM media_transfers WHERE ended_at IS NOT NULL AND user_id IN (
						SELECT user_id FROM media_transfers GROUP BY user_id HAVING count(*) > $1)) ranked
				WHERE place > $1)
			LIMIT $2 FOR UPDATE SKIP LOCKED)`, perAccount); err != nil {
		return fmt.Errorf("trim accounts' transfers: %w", err)
	}
	return nil
}

func inBatches(ctx context.Context, pool *pgxpool.Pool, statement string, bound any) error {
	for {
		tag, err := pool.Exec(ctx, statement, bound, maintainBatch)
		if err != nil || tag.RowsAffected() < maintainBatch {
			return err
		}
	}
}

func (r *Recorder) recordView(ctx context.Context) error {
	view, status := r.view.View(ctx)
	// The next round catches up on a view that could not be refreshed,
	// because the counts are cumulative.
	if !status.Available || status.Stale {
		return nil
	}
	sequences := make(map[streamtelemetry.PublisherRef]uint64, len(view.Publishers))
	for _, publisher := range view.Publishers {
		sequences[publisher.PublisherRef] = publisher.Sequence
	}
	return r.save(ctx, view.Transfers, sequences)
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
	// last was never published, so it carries the number of the snapshot that
	// was. Another server may still save that one, and must not undo this.
	return r.save(ctx, transfers, map[streamtelemetry.PublisherRef]uint64{publisher: last.Sequence + 1})
}

// save writes transfers with the number of the publisher snapshot they come
// from. Every server that shares telemetry sees and saves the same ones. Both
// callers pass them sorted by publisher and ID, so those servers lock the rows
// in the same order.
func (r *Recorder) save(ctx context.Context, transfers []streamtelemetry.GlobalTransferView, sequences map[streamtelemetry.PublisherRef]uint64) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	last, now := r.saved, time.Now()
	r.saved = make(map[transferID]savedCounts, len(transfers))
	moved := make([]streamtelemetry.GlobalTransferView, 0, len(transfers))
	for _, t := range transfers {
		id := transferID{t.Publisher, t.ID, t.StartedAt}
		before, ok := last[id]
		same := ok && before.bytes == t.BytesAccepted && before.requests == t.RequestCount && before.open == t.OpenObservations
		// An open transfer that sends nothing is saved now and then, or its
		// row would close.
		if same && (t.OpenObservations == 0 || now.Sub(before.at) < unseenGrace/2) {
			r.saved[id] = before
			continue
		}
		moved = append(moved, t)
	}
	if err := r.write(ctx, moved, sequences); err != nil {
		return err
	}
	for _, t := range moved {
		r.saved[transferID{t.Publisher, t.ID, t.StartedAt}] = savedCounts{t.BytesAccepted, t.RequestCount, t.OpenObservations, now}
	}
	return nil
}

func (r *Recorder) write(ctx context.Context, transfers []streamtelemetry.GlobalTransferView, sequences map[streamtelemetry.PublisherRef]uint64) error {
	for chunk := range slices.Chunk(transfers, saveBatch) {
		batch := &pgx.Batch{}
		for _, t := range chunk {
			if userID, ok := recordable(t); ok {
				queue(batch, t, userID, sequences[t.Publisher])
			}
		}
		if batch.Len() == 0 {
			continue
		}
		// A batch outside a transaction runs as one.
		if err := r.pool.SendBatch(ctx, batch).Close(); err != nil {
			return fmt.Errorf("save transfers: %w", err)
		}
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

func queue(batch *pgx.Batch, t streamtelemetry.GlobalTransferView, userID int, sequence uint64) {
	// The telemetry id holds NUL separators, which Postgres text refuses.
	sum := sha256.Sum256([]byte(t.ID))
	key := hex.EncodeToString(sum[:])
	var lastByte *time.Time
	if !t.LastByteAccepted.IsZero() {
		lastByte = &t.LastByteAccepted
	}
	// A converted copy has a size of its own, which telemetry does not report.
	// Only the routes that always send the library file are certain of its size
	// when the account has a converted copy too.
	batch.Queue(`INSERT INTO media_transfers (publisher_id, transfer_key, started_at, user_id, profile_id, media_file_id,
			content_id, episode_id, file_size, route, node_id, client_ip, client_name, client_version, user_agent,
			device_id, bytes_sent, request_count, open_requests, last_byte_at, sequence)
		SELECT $1, $2, $17, u.id, $4, $5, COALESCE(f.content_id, ''), COALESCE(f.episode_id, ''),
			CASE WHEN $6 LIKE '/api/v2/direct-download%' OR $6 = '/Items/{id}/Download' OR NOT EXISTS (
				SELECT 1 FROM downloads d WHERE d.media_file_id = $5 AND d.user_id = $3 AND d.format <> 'original')
			THEN COALESCE(f.file_size, 0) ELSE 0 END,
			$6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $18
		FROM users u LEFT JOIN media_files f ON f.id = $5
		WHERE u.id = $3
		ON CONFLICT (publisher_id, transfer_key, started_at) DO UPDATE SET
			bytes_sent = excluded.bytes_sent, request_count = excluded.request_count,
			open_requests = excluded.open_requests, last_byte_at = excluded.last_byte_at,
			client_ip = excluded.client_ip, client_name = excluded.client_name,
			client_version = excluded.client_version, user_agent = excluded.user_agent,
			device_id = excluded.device_id, seen_at = now(), sequence = excluded.sequence, ended_at = NULL
		-- An older snapshot saved late changes nothing, and neither does a newer
		-- one with lower counts, which telemetry can hold for a moment after a
		-- Redis failover. One that says nothing new is written only while the
		-- transfer is open, and often enough to keep the row from closing.
		WHERE excluded.sequence >= media_transfers.sequence
			AND excluded.bytes_sent >= media_transfers.bytes_sent
			AND excluded.request_count >= media_transfers.request_count AND (
			(excluded.bytes_sent, excluded.request_count, excluded.open_requests)
				IS DISTINCT FROM (media_transfers.bytes_sent, media_transfers.request_count, media_transfers.open_requests)
			OR (excluded.open_requests > 0 AND media_transfers.seen_at < now() - $19::interval))`,
		t.Publisher.PublisherID, key, userID, t.ProfileID, t.MediaFileID,
		t.Pattern, t.Publisher.NodeID, t.ViewerIP, t.Client.Name, t.Client.Version, t.UserAgent,
		t.DeviceID, t.BytesAccepted, t.RequestCount, t.OpenObservations, lastByte, t.StartedAt, int64(sequence), unseenGrace/2) //nolint:gosec // one snapshot a second never reaches the sign bit
}
