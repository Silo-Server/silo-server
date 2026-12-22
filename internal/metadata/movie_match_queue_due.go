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
			JOIN media_folders folders ON folders.id = mf.media_folder_id
			LEFT JOIN media_items mi ON mi.content_id = mf.content_id
			WHERE q.state = 'pending'
			  AND q.available_at <= NOW()
			  AND ` + movieQueueClaimEligibleCond

// HasDue reports whether Claim could take a job.
func (r *MovieMatchQueueRepository) HasDue(ctx context.Context) (bool, error) {
	var due bool
	err := r.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1`+movieQueueDue+`)`).Scan(&due)
	if err != nil {
		return false, fmt.Errorf("checking for due movie_match_queue jobs: %w", err)
	}
	return due, nil
}
