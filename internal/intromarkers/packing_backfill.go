package intromarkers

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// PackExistingAnalysis runs once after the upgrade, independently of whether
// detection is scheduled or the media is online. Yield the connection between
// batches and pace the CPU and WAL work on large libraries.
func PackExistingAnalysis(ctx context.Context, pool *pgxpool.Pool) {
	for ctx.Err() == nil {
		batchCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		var done bool
		err := pgx.BeginFunc(batchCtx, pool, func(tx pgx.Tx) error {
			var err error
			done, err = packMarkerBatch(batchCtx, tx, 64)
			return err
		})
		cancel()
		delay := 100 * time.Millisecond
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			slog.WarnContext(ctx, "could not pack existing marker analysis, will retry", "error", err)
			delay = time.Minute
		} else if done {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
	}
}

func packMarkerBatch(ctx context.Context, tx pgx.Tx, limit int) (bool, error) {
	// Serialize competing API nodes on the checkpoint alone. A rollback
	// leaves the same batch available to any node.
	var fileID, through int64
	var version int
	var config string
	err := tx.QueryRow(ctx, `
		SELECT last_file_id, last_version, last_config_hash, through_file_id
		FROM marker_packing_cursor FOR UPDATE`).Scan(&fileID, &version, &config, &through)
	if errors.Is(err, pgx.ErrNoRows) {
		return true, nil
	}
	if err != nil {
		return false, err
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
		return false, err
	}
	defer rows.Close()
	var batch pgx.Batch
	var scanned int
	for rows.Next() {
		var kind, format string
		var payload []byte
		if err := rows.Scan(&fileID, &version, &config, &kind, &format, &payload); err != nil {
			return false, err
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
		// Update only the bytes we read, preserving all freshness metadata.
		batch.Queue(`
			UPDATE media_intro_fingerprints SET fingerprint_format = $1, points = $2
			WHERE media_file_id = $3 AND algorithm_version = $4 AND config_hash = $5
			  AND kind = $6 AND status = 'complete' AND fingerprint_format = $7 AND points = $8`,
			packedFormat, packed, fileID, version, config, kind, format, payload)
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	done := scanned < limit
	if done {
		batch.Queue(`DELETE FROM marker_packing_cursor`)
	} else {
		batch.Queue(`UPDATE marker_packing_cursor SET last_file_id = $1, last_version = $2, last_config_hash = $3`,
			fileID, version, config)
	}
	return done, tx.SendBatch(ctx, &batch).Close()
}
