package metadata

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/models"
)

// MovieExtraAttacher publishes the owners the scanner actually updated, even
// when another path in the batch still needs a retry.
func (w *MatchWorker) MovieExtraAttacher(attach func(context.Context, models.MovieExtraBatch) (map[string]struct{}, error)) func(context.Context, models.MovieExtraBatch) error {
	return func(ctx context.Context, batch models.MovieExtraBatch) error {
		parents, err := attach(ctx, batch)
		for _, former := range batch.FormerOwners {
			if _, published := parents[former]; !published {
				w.publishCatalogItemChanged(ctx, batch.FolderID, former, "metadata_updated")
			}
		}
		for parent := range parents {
			w.publishCatalogItemChanged(ctx, batch.FolderID, parent, "metadata_updated")
		}
		return err
	}
}

func (r *MovieMatchQueueRepository) SetExtraAttacher(attach func(context.Context, models.MovieExtraBatch) error) {
	r.attachExtras = attach
}

// DeferMovieExtras hands the discovered paths to an independent matcher.
// Registration and completion serialize on the same queue row: if completion
// wins, the scanner retains the path and its immediate retry sees the link.
func (r *MovieMatchQueueRepository) DeferMovieExtras(ctx context.Context, folderID int, assignPaths func([]string) map[string][]string) (map[string]bool, error) {
	rows, err := r.pool.Query(ctx, `
 SELECT mf.id, mf.file_path
 FROM movie_match_queue q JOIN media_files mf ON mf.id=q.media_file_id
 LEFT JOIN media_items mi ON mi.content_id=mf.content_id
 WHERE q.media_folder_id=$1 AND mf.media_folder_id=$1 AND q.state IN ('pending', 'parked')
   AND `+movieQueueFileNeedsMatchCond, folderID)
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
	files := make([]string, len(movies))
	for i, m := range movies {
		files[i] = m.path
	}
	byMovie := assignPaths(files)
	deferred := make(map[string]bool)
	for _, m := range movies {
		paths := byMovie[m.path]
		if len(paths) == 0 {
			continue
		}
		// Failed matches can display extras now. Even a parked match can
		// later be retried and delete the provisional owner during a rebind.
		var waitForMatch bool
		err := r.pool.QueryRow(ctx, `
 UPDATE movie_match_queue q
 SET deferred_extra_paths=ARRAY(SELECT DISTINCT unnest(deferred_extra_paths || $3::text[]))
 FROM media_files mf LEFT JOIN media_items mi ON mi.content_id=mf.content_id
 WHERE q.media_folder_id=$1 AND q.media_file_id=$2 AND q.state IN ('pending', 'parked')
   AND mf.id=$2 AND mf.media_folder_id=$1 AND mf.file_path=$4
   AND `+movieQueueFileNeedsMatchCond+`
 RETURNING q.failure_kind='' AND lower(trim(COALESCE(mi.status, 'pending')))='pending'`, folderID, m.id, paths, m.path).Scan(&waitForMatch)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
		// Retry immediately if any candidate finished during registration.
		for _, path := range paths {
			if _, seen := deferred[path]; !seen || !waitForMatch {
				deferred[path] = waitForMatch
			}
		}
	}
	return deferred, nil
}

// A successful match keeps its lease until the scanner acknowledges the paths.
// Failures and requested reruns release their leases. Use the returned queue
// state so their provisional attachment cannot acknowledge the next attempt.
func (r *MovieMatchQueueRepository) finishExtras(ctx context.Context, row pgx.Row, fileID int, attached, handOff bool) error {
	batch := models.MovieExtraBatch{FileID: fileID}
	err := row.Scan(&batch.FolderID, &batch.Paths, &batch.UpdatedAt, &batch.LeaseToken, &batch.FormerOwners)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("finishing movie queue row: %w", err)
	}
	if len(batch.Paths) == 0 {
		return nil
	}
	if attached {
		// A deleted row returns its old lease token; a kept rerun clears it.
		if handOff && batch.LeaseToken != "" {
			r.handOffExtras(ctx, batch)
		}
		return nil
	}
	if r.attachExtras == nil {
		err = errors.New("movie extra attacher unavailable")
	} else {
		err = r.attachExtras(ctx, batch)
	}
	if err != nil {
		slog.WarnContext(ctx, "metadata: attaching deferred extras failed", "folder_id", batch.FolderID, "error", err)
	}
	if batch.LeaseToken == "" {
		return nil
	}
	if err == nil {
		return r.completeMovie(ctx, fileID, batch.LeaseToken, true, false)
	}
	_, err = r.pool.Exec(ctx, `
 UPDATE movie_match_queue
 SET lease_token='', available_at=CASE WHEN rerun_requested THEN NOW() ELSE NOW() + $3::interval END,
     state=CASE WHEN extra_attempts >= 3 AND NOT rerun_requested THEN 'parked' ELSE 'pending' END,
     parked_at=CASE WHEN extra_attempts >= 3 AND NOT rerun_requested THEN NOW() END,
     failure_kind='', failure_detail='{}'::jsonb, deterministic_attempt_count=0,
     last_error='Could not attach local movie extras', updated_at=NOW()
 WHERE media_file_id=$1 AND lease_token=$2`, fileID, batch.LeaseToken, intervalLiteral(movieQueueRetryDelay))
	return err
}

// handOffExtras attaches the extras a skipped file's job carried. The file
// owns nothing and its job is gone, so a sibling can own them now. A batch
// without a file ID carries no claim, as in a scan, and the scanner still
// rechecks each owner when it writes. Unresolved paths wait for the next scan.
func (r *MovieMatchQueueRepository) handOffExtras(ctx context.Context, batch models.MovieExtraBatch) {
	if r.attachExtras == nil {
		return
	}
	batch.FileID, batch.LeaseToken = 0, ""
	if err := r.attachExtras(ctx, batch); err != nil {
		slog.WarnContext(ctx, "metadata: handing off extras of a skipped movie file failed", "folder_id", batch.FolderID, "error", err)
	}
}

var errMovieConverted = errors.New("movie file converted to an extra")

// A trailer conversion clears the link and may remove the movie. Keep the
// primary file stable through commit without holding it during provider calls.
func guardMovieMatch(ctx context.Context, tx pgx.Tx, fileID int) error {
	if fileID == 0 {
		return nil
	}
	tag, err := tx.Exec(ctx, "SELECT 1 FROM media_files WHERE id=$1 AND extra_id IS NULL FOR SHARE", fileID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return errMovieConverted
	}
	return nil
}
