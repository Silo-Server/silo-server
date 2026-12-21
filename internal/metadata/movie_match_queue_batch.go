package metadata

import (
	"context"
	"fmt"
	"slices"
	"strconv"
)

// EnqueueMovieFiles upserts eligible movie_match_queue rows and removes stale
// rows for all fileIDs in a single transaction, sorting IDs for deterministic
// row locking.
func (r *MovieMatchQueueRepository) EnqueueMovieFiles(ctx context.Context, fileIDs []int) error {
	if err := r.requireConfigured(); err != nil {
		return err
	}
	if len(fileIDs) == 0 {
		return nil
	}
	sorted := slices.Clone(fileIDs)
	slices.Sort(sorted)
	sorted = slices.Compact(sorted)
	for _, id := range sorted {
		if err := requirePositiveMovieQueueID("file id", id); err != nil {
			return err
		}
	}

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin movie queue batch enqueue transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, `
		INSERT INTO movie_match_queue (
			media_file_id,
			media_folder_id,
			input_fingerprint,
			matcher_revision,
			available_at,
			updated_at
		)
		SELECT
			mf.id,
			mf.media_folder_id,
			`+matchQueueInputFingerprintSQL(movieMatchQueueFileIdentitySQL, "'movie'", "mf.media_folder_id", "folders.metadata_language", movieMatcherRevision)+`,
			`+strconv.Itoa(movieMatcherRevision)+`,
			NOW(),
			NOW()
		FROM media_files mf
		JOIN media_folders folders ON folders.id = mf.media_folder_id
		LEFT JOIN media_items mi ON mi.content_id = mf.content_id
		WHERE mf.id = ANY($1::int[])
		  AND `+movieQueueFileEligibleCond+`
		ORDER BY mf.id
		ON CONFLICT (media_file_id) DO UPDATE
		SET media_folder_id = EXCLUDED.media_folder_id,
			available_at = CASE
				WHEN (movie_match_queue.input_fingerprint <> EXCLUDED.input_fingerprint OR movie_match_queue.matcher_revision <> EXCLUDED.matcher_revision) AND movie_match_queue.lease_token = '' THEN LEAST(movie_match_queue.available_at, EXCLUDED.available_at)
				WHEN movie_match_queue.input_fingerprint <> EXCLUDED.input_fingerprint OR movie_match_queue.matcher_revision <> EXCLUDED.matcher_revision THEN movie_match_queue.available_at
				ELSE GREATEST(movie_match_queue.available_at, EXCLUDED.available_at)
			END,
			state = CASE WHEN movie_match_queue.input_fingerprint <> EXCLUDED.input_fingerprint OR movie_match_queue.matcher_revision <> EXCLUDED.matcher_revision THEN 'pending' ELSE movie_match_queue.state END,
			deterministic_attempt_count = CASE WHEN movie_match_queue.input_fingerprint <> EXCLUDED.input_fingerprint OR movie_match_queue.matcher_revision <> EXCLUDED.matcher_revision THEN 0 ELSE movie_match_queue.deterministic_attempt_count END,
			failure_kind = CASE WHEN movie_match_queue.input_fingerprint <> EXCLUDED.input_fingerprint OR movie_match_queue.matcher_revision <> EXCLUDED.matcher_revision THEN '' ELSE movie_match_queue.failure_kind END,
			failure_detail = CASE WHEN movie_match_queue.input_fingerprint <> EXCLUDED.input_fingerprint OR movie_match_queue.matcher_revision <> EXCLUDED.matcher_revision THEN '{}'::jsonb ELSE movie_match_queue.failure_detail END,
			last_error = CASE WHEN movie_match_queue.input_fingerprint <> EXCLUDED.input_fingerprint OR movie_match_queue.matcher_revision <> EXCLUDED.matcher_revision THEN '' ELSE movie_match_queue.last_error END,
			parked_at = CASE WHEN movie_match_queue.input_fingerprint <> EXCLUDED.input_fingerprint OR movie_match_queue.matcher_revision <> EXCLUDED.matcher_revision THEN NULL ELSE movie_match_queue.parked_at END,
			rerun_requested = CASE WHEN movie_match_queue.input_fingerprint <> EXCLUDED.input_fingerprint OR movie_match_queue.matcher_revision <> EXCLUDED.matcher_revision THEN true ELSE movie_match_queue.rerun_requested END,
			input_fingerprint = EXCLUDED.input_fingerprint,
			matcher_revision = EXCLUDED.matcher_revision,
			updated_at = NOW()
	`, sorted); err != nil {
		return fmt.Errorf("upserting movie queue batch: %w", err)
	}

	if _, err := tx.Exec(ctx, recoverParkedMovieExtras+`
			  AND q.media_file_id = ANY($1::int[])
			RETURNING q.media_file_id
		)
		DELETE FROM movie_match_queue q
		WHERE q.media_file_id = ANY($1::int[])
		  AND q.media_file_id NOT IN (SELECT media_file_id FROM recovered)
		  AND NOT EXISTS (
			SELECT 1
			FROM media_files mf
			JOIN media_folders folders ON folders.id = mf.media_folder_id
			LEFT JOIN media_items mi ON mi.content_id = mf.content_id
			WHERE mf.id = q.media_file_id
			  AND `+movieQueueClaimEligibleCond+`
		  )
	`, sorted); err != nil {
		return fmt.Errorf("deleting stale movie queue batch: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit movie queue batch enqueue transaction: %w", err)
	}
	return nil
}
