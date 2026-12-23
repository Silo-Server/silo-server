package metadata

import (
	"context"
	"fmt"
)

// movieQueueDue is the FROM and WHERE of the rows Claim takes. A due row can
// stay behind that nothing may claim, such as one of a disabled library.
const movieQueueDue = `
			FROM movie_match_queue q
			JOIN media_files mf ON mf.id = q.media_file_id
			CROSS JOIN LATERAL (
				SELECT (` + movieQueueExtrasOnly + `) AS extras_only
				FROM media_folders folders
				LEFT JOIN media_items mi ON mi.content_id = mf.content_id
				WHERE folders.id = mf.media_folder_id
				  AND ` + movieQueueClaimEligibleCond + `
				OFFSET 0
			) eligible
			WHERE q.state = 'pending'
			  AND q.available_at <= NOW()
			  AND mf.missing_since IS NULL AND mf.extra_id IS NULL`

// seriesRootQueueDue is movieQueueDue for the series root queue.
const seriesRootQueueDue = `
			FROM series_root_match_queue q
			CROSS JOIN LATERAL (
				SELECT 1
				FROM media_folders folders
				WHERE folders.id = q.media_folder_id
				  AND folders.enabled = true
				  AND lower(trim(folders.type)) IN ('series', 'tv', 'show', 'tvshows', 'mixed')
				  AND EXISTS (
					SELECT 1
					FROM media_files mf
					LEFT JOIN media_items mi ON mi.content_id = mf.content_id
					WHERE mf.media_folder_id = q.media_folder_id
					  AND mf.observed_root_path = q.observed_root_path
					  AND (
						lower(trim(folders.type)) IN ('series', 'tv', 'show', 'tvshows') OR
						lower(trim(mf.base_type)) = 'series'
					  )
					  AND mf.missing_since IS NULL AND mf.extra_id IS NULL
					  AND mf.observed_root_path <> ''
					  AND mi.match_ignored_at IS NULL
					  AND (q.rerun_requested OR q.lease_forced_rerun OR (
						mf.content_id IS NULL OR mf.content_id = '' OR
						lower(trim(COALESCE(mi.status, ''))) IN ('pending', 'unmatched', 'ambiguous')
					  ))
				  )
				OFFSET 0
			) eligible
			WHERE q.state = 'pending'
			  AND q.available_at <= NOW()`

// HasDue reports whether Claim could take a job.
func (r *MovieMatchQueueRepository) HasDue(ctx context.Context) (bool, error) {
	var due bool
	err := r.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1`+movieQueueDue+`)`).Scan(&due)
	if err != nil {
		return false, fmt.Errorf("checking for due movie_match_queue jobs: %w", err)
	}
	return due, nil
}

// HasDue reports whether Claim could take a job.
func (r *SeriesRootMatchQueueRepository) HasDue(ctx context.Context) (bool, error) {
	var due bool
	err := r.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1`+seriesRootQueueDue+`)`).Scan(&due)
	if err != nil {
		return false, fmt.Errorf("checking for due series_root_match_queue jobs: %w", err)
	}
	return due, nil
}
