package metadata

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/jackc/pgx/v5"
)

func (r *MovieMatchQueueRepository) SetExtraAttacher(attach func(context.Context, int, []string) error) {
	r.attachExtras = attach
}

// DeferMovieExtras hands the discovered paths to an independent matcher.
// Registration and completion serialize on the same queue row: if completion
// wins, the scanner retains the path and its immediate retry sees the link.
func (r *MovieMatchQueueRepository) DeferMovieExtras(ctx context.Context, folderID int, pathsForMovie func(string) []string) ([]string, error) {
	rows, err := r.pool.Query(ctx, `
 SELECT mf.id, mf.file_path
 FROM movie_match_queue q JOIN media_files mf ON mf.id=q.media_file_id
 WHERE q.media_folder_id=$1 AND mf.media_folder_id=$1 AND q.state='pending'
   AND q.lease_token<>'' AND q.available_at>NOW()
   AND (mf.content_id IS NULL OR mf.content_id='')`, folderID)
	if err != nil {
		return nil, err
	}
	type movie struct {
		id   int
		path string
	}
	movies, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (movie, error) {
		var m movie
		err := row.Scan(&m.id, &m.path)
		return m, err
	})
	if err != nil {
		return nil, err
	}
	var deferred []string
	for _, m := range movies {
		paths := pathsForMovie(m.path)
		if len(paths) == 0 {
			continue
		}
		tag, err := r.pool.Exec(ctx, `
 UPDATE movie_match_queue
 SET deferred_extra_paths=ARRAY(SELECT DISTINCT unnest(deferred_extra_paths || $3::text[]))
 WHERE media_folder_id=$1 AND media_file_id=$2 AND lease_token<>''`, folderID, m.id, paths)
		if err != nil {
			return deferred, err
		}
		if tag.RowsAffected() != 0 {
			deferred = append(deferred, paths...)
		}
	}
	return deferred, nil
}

// Only the worker still holding the lease receives the paths. Attachment
// failure must not change the outcome of an already completed match.
func (r *MovieMatchQueueRepository) finishExtras(ctx context.Context, row pgx.Row) error {
	var folderID int
	var paths []string
	err := row.Scan(&folderID, &paths)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("finishing movie queue row: %w", err)
	}
	if len(paths) > 0 && r.attachExtras != nil {
		if err := r.attachExtras(ctx, folderID, paths); err != nil {
			slog.WarnContext(ctx, "metadata: attaching deferred extras failed", "folder_id", folderID, "error", err)
		}
	}
	return nil
}
