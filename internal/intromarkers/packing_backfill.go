package intromarkers

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/blobstore"
)

var errPackingProbeRequired = errors.New("marker packing requires a disk space check")
var errPackingStaleProbe = errors.New("outdated disk space check")

type packingSpace struct {
	checkedAt          time.Time
	available, reserve int64
	err                error
}

func measurePackingSpace(path string) packingSpace {
	available, reserve, ok, err := blobstore.FreeSpace(path)
	if !ok && err == nil {
		err = errors.New("filesystem reports no size")
	}
	return packingSpace{available: available, reserve: reserve, err: err}
}

// Timestamp the start of a probe on the same clock as the shared retry
// deadline. Never hold a connection or lock across the filesystem call.
func checkPackingSpace(ctx context.Context, pool *pgxpool.Pool, path string) (packingSpace, error) {
	if path == "" {
		// PostgreSQL has no portable free-space query for a remote host.
		return packingSpace{}, nil
	}
	var started time.Time
	if err := pool.QueryRow(ctx, `SELECT clock_timestamp() FROM marker_packing_cursor`).Scan(&started); err != nil {
		return packingSpace{}, err
	}
	space := measurePackingSpace(path)
	space.checkedAt = started
	return space, nil
}

func (s packingSpace) paused() bool {
	return s.err != nil || s.available < s.reserve
}

type packingProgress struct {
	scanned, packed, saved int64
	done, clockReset       bool
}

// PackExistingAnalysis runs once after the upgrade, independently of whether
// detection is scheduled or the media is online. Yield the connection between
// batches and pace the CPU and WAL work on large libraries.
func PackExistingAnalysis(ctx context.Context, pool *pgxpool.Pool, storagePath string) {
	log := slog.With("component", "intromarkers", "disk_check", storagePath != "")
	var nextReport time.Time
	var paused bool
	for ctx.Err() == nil {
		batchCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		var p packingProgress
		space, err := checkPackingSpace(batchCtx, pool, storagePath)
		if err == nil {
			err = pgx.BeginFunc(batchCtx, pool, func(tx pgx.Tx) error {
				return p.batch(batchCtx, tx, 64, space)
			})
		}
		cancel()
		delay := 100 * time.Millisecond
		var pgErr *pgconn.PgError
		switch {
		case errors.Is(err, pgx.ErrNoRows), ctx.Err() != nil:
			return
		case errors.Is(err, errPackingProbeRequired):
			log.WarnContext(ctx, "guarded marker analysis packing cannot run on this node without a database volume probe. Set SILO_POSTGRES_STORAGE_PATH to a readable path on the PostgreSQL volume, use bundled PostgreSQL, or let another monitored API or integrated server finish")
			return
		case errors.Is(err, errPackingStaleProbe), err == nil && p.clockReset:
			if !paused {
				log.InfoContext(ctx, "marker analysis packing paused this worker because its database disk reading came before a shared pause deadline or the database clock went backward, will retry automatically")
			}
			paused = true
			delay = time.Minute
		case errors.As(err, &pgErr) && pgErr.Code == "55P03":
			// Retry a short conflict promptly, but avoid rewriting and
			// rolling back the same page every second during a long scan.
			delay = time.Minute
			if !paused {
				log.InfoContext(ctx, "marker analysis packing yielded to a busy database row, will retry automatically")
				delay = time.Second
			}
			paused = true
		case errors.As(err, &pgErr) && pgErr.Code == "53100":
			if !paused {
				log.WarnContext(ctx, "marker analysis packing paused because PostgreSQL reported a full disk, will retry automatically")
			}
			paused = true
			delay = time.Minute
		case err != nil:
			log.WarnContext(ctx, "could not pack existing marker analysis, will retry", "error", err)
			delay = time.Minute
		default:
			// Only report totals after the matching commit succeeded.
			if p.done || paused != space.paused() || !time.Now().Before(nextReport) {
				p.report(ctx, log, space, paused)
				nextReport = time.Now().Add(time.Minute)
				if space.paused() {
					nextReport = time.Now().Add(time.Hour)
				}
			}
			if p.done {
				return
			}
			paused = space.paused()
			if paused {
				delay = time.Minute
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
	}
}

func (p packingProgress) report(ctx context.Context, log *slog.Logger, space packingSpace, wasPaused bool) {
	log = log.With("rows_scanned", p.scanned, "rows_packed", p.packed, "payload_bytes_saved", p.saved)
	switch {
	case space.err != nil:
		log.WarnContext(ctx, "marker analysis packing paused only this worker because the configured database volume path could not be read, will retry automatically", "error", space.err)
	case space.paused():
		log.WarnContext(ctx, "marker analysis packing paused due to low database disk space, will retry automatically", "available_bytes", space.available, "reserve_bytes", space.reserve)
	case p.done:
		log.InfoContext(ctx, "marker analysis packing finished")
	case wasPaused:
		log.InfoContext(ctx, "marker analysis packing resumed")
	default:
		log.InfoContext(ctx, "marker analysis packing in progress")
	}
}

func (p *packingProgress) batch(ctx context.Context, tx pgx.Tx, limit int, space packingSpace) error {
	// An unreadable path only describes this node. Do not publish it
	// as a measurement of the shared database volume.
	if space.err != nil {
		return tx.QueryRow(ctx, `
			SELECT rows_scanned, rows_packed, payload_bytes_saved FROM marker_packing_cursor`).
			Scan(&p.scanned, &p.packed, &p.saved)
	}
	// Serialize competing API nodes on the checkpoint alone. A rollback
	// leaves the same batch available to any node.
	var fileID, through int64
	var version int
	var config string
	var requiresCheck bool
	var retryAt *time.Time
	var now time.Time
	err := tx.QueryRow(ctx, `
		SELECT last_file_id, last_version, last_config_hash, through_file_id,
		       rows_scanned, rows_packed, payload_bytes_saved, requires_space_check, space_retry_at, clock_timestamp()
		FROM marker_packing_cursor FOR UPDATE`).
		Scan(&fileID, &version, &config, &through, &p.scanned, &p.packed, &p.saved, &requiresCheck, &retryAt, &now)
	if err != nil {
		return err
	}
	if requiresCheck && space.reserve == 0 {
		return errPackingProbeRequired
	}
	// After a backward clock step, even a pre-pause probe can look
	// current. Commit a new deadline without advancing the checkpoint.
	// Only a later probe can resume the pass.
	p.clockReset = retryAt != nil && retryAt.After(now.Add(time.Minute))
	if !p.clockReset && (space.checkedAt.After(now) || (retryAt != nil && space.checkedAt.Before(*retryAt))) {
		return errPackingStaleProbe
	}
	if p.clockReset || space.paused() {
		_, err = tx.Exec(ctx, `UPDATE marker_packing_cursor
			SET requires_space_check = true, space_retry_at = clock_timestamp() + interval '1 minute'`)
		return err
	}

	// Page by the whole primary key, even through stretches of already
	// packed rows. Fetch bytes only for formats we can convert.
	rows, err := tx.Query(ctx, `
		SELECT media_file_id, algorithm_version, config_hash, kind, fingerprint_format,
		       CASE WHEN status = 'complete' AND kind IN ($5, $6, $7)
		                 AND fingerprint_format IN ($8, $9, $10) THEN points END
		FROM media_intro_fingerprints
		WHERE (media_file_id, algorithm_version, config_hash) > ($1, $2, $3)
		  AND media_file_id <= $4
		ORDER BY media_file_id, algorithm_version, config_hash
		LIMIT $11`, fileID, version, config, through,
		ArtifactKindIntroFingerprint, ArtifactKindCreditsFingerprint, ArtifactKindCreditsTail,
		ChromaprintFormat, chromaprintSilenceFormat, creditsTailFormat, limit)
	if err != nil {
		return err
	}
	defer rows.Close()
	var batch pgx.Batch
	var scanned int
	for rows.Next() {
		var kind, format string
		var payload []byte
		if err := rows.Scan(&fileID, &version, &config, &kind, &format, &payload); err != nil {
			return err
		}
		scanned++
		if len(payload) == 0 {
			continue
		}
		packedFormat, packed, ok := packPayload(format, payload)
		if !ok {
			continue
		}
		// A detector may have replaced the analysis while we packed it.
		// Lock just the unchanged tuple for this statement. NOWAIT gives
		// way to cascade deletes that visit these rows in another order.
		// Never keep a physical tuple ID across statements.
		saved := len(payload) - len(packed)
		batch.Queue(`
			UPDATE media_intro_fingerprints SET fingerprint_format = $1, points = $2
			WHERE ctid = (
				SELECT ctid FROM media_intro_fingerprints
				WHERE media_file_id = $3 AND algorithm_version = $4 AND config_hash = $5
				  AND kind = $6 AND status = 'complete' AND fingerprint_format = $7 AND points = $8
				FOR NO KEY UPDATE NOWAIT
			)`,
			packedFormat, packed, fileID, version, config, kind, format, payload).Exec(func(tag pgconn.CommandTag) error {
			if tag.RowsAffected() == 1 {
				p.packed++
				p.saved += int64(saved)
			}
			return nil
		})
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if batch.Len() > 0 {
		if err := tx.SendBatch(ctx, &batch).Close(); err != nil {
			return err
		}
	}
	p.scanned += int64(scanned)
	p.done = scanned < limit
	if p.done {
		_, err = tx.Exec(ctx, `DELETE FROM marker_packing_cursor`)
	} else {
		_, err = tx.Exec(ctx, `
			UPDATE marker_packing_cursor
			SET last_file_id = $1, last_version = $2, last_config_hash = $3,
			    rows_scanned = $4, rows_packed = $5, payload_bytes_saved = $6,
			    requires_space_check = $7`,
			fileID, version, config, p.scanned, p.packed, p.saved, space.reserve > 0)
	}
	return err
}
