package metadata

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/Silo-Server/silo-server/internal/models"
)

const movieRetryBatchSize = 1000

// Compare only the evidence a local provider contributes to movie search.
// Hash the same fields seen by the matcher, so a same-size NFO correction is
// noticed even when the changed file retained the original timestamp.
func movieIdentityDigest(results []SearchResult) string {
	var entries []string
	for _, result := range results {
		if !nonCorroboratingSources[result.Provider] {
			continue
		}
		entries = append(entries, fmt.Sprintf("%s\x00%s\x00%d\x00%v", result.Provider, result.Name, result.Year, result.ProviderIDs))
	}
	if len(entries) == 0 {
		return ""
	}
	return hashSidecarEntries(entries)
}

type rejectedMovieInput struct {
	id         int
	file, root string
	digest     string
	updatedAt  time.Time
}

// Queue attempts search one movie file at a time. Use the same path and
// directory eligibility, and close the cursor before accessing media.
func (r *MovieMatchQueueRepository) rejectedMovieInputs(ctx context.Context, folderID int, pathPrefix string, ids []string) ([]rejectedMovieInput, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT mf.id, mf.file_path, COALESCE(l.observed_root_path, ''),
		       COALESCE(mf.group_key_version, 0), COALESCE(mf.content_group_key, ''),
		       COALESCE(l.content_group_count, 0), COALESCE(l.primary_group_key_version, 0),
		       COALESCE(l.primary_content_group_key, ''), COALESCE(q.failure_detail->>'local_digest', ''), q.updated_at
		FROM movie_match_queue q
		JOIN media_files mf ON mf.id = q.media_file_id
		LEFT JOIN observed_media_locations l ON l.media_folder_id = mf.media_folder_id AND l.observed_root_path = mf.observed_root_path
		WHERE q.media_folder_id = $1 AND mf.media_folder_id = $1 AND mf.content_id = ANY($4::text[])
		  AND (mf.file_path = $2 OR mf.file_path LIKE $3 ESCAPE '\')
		  AND mf.missing_since IS NULL AND mf.extra_id IS NULL
		  AND q.failure_kind = 'candidate_rejected' AND q.deterministic_attempt_count > 0
		  AND NOT q.rerun_requested AND NOT q.lease_forced_rerun AND q.lease_token = ''
		  AND (q.state = 'parked' OR q.available_at > NOW())
	`, folderID, pathPrefix, pathPrefixLike(pathPrefix), ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var inputs []rejectedMovieInput
	for rows.Next() {
		var input rejectedMovieInput
		var loc models.ObservedMediaLocation
		var version int
		var key string
		if err := rows.Scan(&input.id, &input.file, &loc.ObservedRootPath, &version, &key,
			&loc.ContentGroupCount, &loc.PrimaryGroupKeyVersion, &loc.PrimaryContentGroupKey, &input.digest, &input.updatedAt); err != nil {
			return nil, err
		}
		if loc.ObservedRootPath != "" && usableSidecarLocation(&loc, version, key) {
			input.root = loc.ObservedRootPath
		}
		inputs = append(inputs, input)
	}
	return inputs, rows.Err()
}

// A local edit gets a fresh attempt through the normal claim path. A later
// queue write (including a claim by another node) wins over the snapshot.
func (r *MovieMatchQueueRepository) wakeLocalMovie(ctx context.Context, input rejectedMovieInput) (bool, error) {
	tag, err := r.pool.Exec(ctx, `
		UPDATE movie_match_queue
		SET state = 'pending', available_at = NOW(), parked_at = NULL, deterministic_attempt_count = 0,
			failure_kind = '', failure_detail = '{}'::jsonb, last_error = '', updated_at = NOW()
		WHERE media_file_id = $1 AND updated_at = $2 AND lease_token = ''
		  AND failure_kind = 'candidate_rejected' AND NOT rerun_requested AND NOT lease_forced_rerun
	`, input.id, input.updatedAt)
	return tag.RowsAffected() > 0, err
}

// RejectedContentIDsAwaitingBackoff returns the listed items whose every file
// sits in the queue as a deterministic candidate_rejected failure that is
// parked or backed off, with no rerun requested. Their inputs are unchanged
// since the rejection (a change wakes the row and requests a rerun), so
// matching them again would repeat the same provider lookups.
func (r *MovieMatchQueueRepository) RejectedContentIDsAwaitingBackoff(ctx context.Context, contentIDs []string) (map[string]struct{}, error) {
	if err := r.requireConfigured(); err != nil {
		return nil, err
	}
	rejected := make(map[string]struct{})
	for batch := range slices.Chunk(contentIDs, movieRetryBatchSize) {
		if err := r.collectRejectedMovies(ctx, batch, rejected); err != nil {
			return nil, err
		}
	}
	return rejected, nil
}

func (r *MovieMatchQueueRepository) collectRejectedMovies(ctx context.Context, contentIDs []string, rejected map[string]struct{}) error {
	rows, err := r.pool.Query(ctx, `
		SELECT mf.content_id
		FROM media_files mf
		LEFT JOIN movie_match_queue q ON q.media_file_id = mf.id
		WHERE mf.content_id = ANY($1::text[])
		  AND mf.missing_since IS NULL AND mf.extra_id IS NULL
		GROUP BY mf.content_id
		HAVING bool_and(
			q.media_file_id IS NOT NULL
			AND q.failure_kind = 'candidate_rejected'
			AND q.deterministic_attempt_count > 0
			AND NOT q.rerun_requested AND NOT q.lease_forced_rerun
			AND q.lease_token = ''
			AND (q.state = 'parked' OR q.available_at > NOW())
		)
	`, contentIDs)
	if err != nil {
		return fmt.Errorf("listing rejected movie queue items: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return fmt.Errorf("scanning rejected movie queue item: %w", err)
		}
		rejected[id] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterating rejected movie queue items: %w", err)
	}
	return nil
}
