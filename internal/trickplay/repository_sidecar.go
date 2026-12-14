package trickplay

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/pathscope"
)

// The queue's sidecar steps: recording what an attempt found beside its file,
// giving up a refused sidecar's upload, parking a file in a library that only
// imports, and recording what a scan saw (see Service.CheckSidecars).

// SidecarCheck is what an attempt found beside its file: the sidecar
// fingerprint it read, why no sidecar was usable (empty when one was), and
// the recipe it read them under, since a sidecar refused under one recipe
// may fit another. Observed is the scan's fingerprint as the claim read it.
// The attempt's own reading replaces it, unless a scan recorded another
// during the attempt, so a file whose sidecar changed since the scan is not
// requeued again and again until the next scan, and a change a scan saw
// mid-attempt still requeues it.
type SidecarCheck struct {
	Fingerprint string
	Status      string
	Recipe      string
	Observed    *string
}

// recordCheckSQL is the SET clause that records a SidecarCheck from
// parameters $2 (fingerprint), $3 (status), $4 (observed), and $5 (recipe).
const recordCheckSQL = `evaluated_sidecar_fp = $2, sidecar_status = NULLIF($3, ''), sidecar_recipe = NULLIF($5, ''),
	observed_sidecar_fp = CASE WHEN observed_sidecar_fp IS NOT DISTINCT FROM $4::text THEN $2 ELSE observed_sidecar_fp END`

// RecordSidecarCheck records the sidecar fingerprint an attempt read and why
// it found no usable sidecar, before FFmpeg makes the sheets instead. It
// reports false when the lease was lost.
func (r *Repository) RecordSidecarCheck(ctx context.Context, fileID int, leaseToken string, check SidecarCheck) (bool, error) {
	return r.fenced(ctx, fileID, leaseToken, func(tx pgx.Tx, _ fencedRow) (bool, error) {
		_, err := tx.Exec(ctx, `
			UPDATE public.media_file_trickplay SET `+recordCheckSQL+`, updated_at = now()
			WHERE media_file_id = $1`, fileID, check.Fingerprint, check.Status, check.Observed, check.Recipe)
		if err != nil {
			return false, fmt.Errorf("record trickplay sidecar check: %w", err)
		}
		return true, nil
	})
}

// AbandonUpload queues the revision the attempt started uploading for
// deletion, so a sidecar refused partway leaves room for FFmpeg's.
func (r *Repository) AbandonUpload(ctx context.Context, fileID int, leaseToken string) (bool, error) {
	return r.fenced(ctx, fileID, leaseToken, func(tx pgx.Tx, current fencedRow) (bool, error) {
		if current.workRevision == nil {
			return true, nil
		}
		if err := queueRevision(ctx, tx, fileID, *current.workRevision, nil); err != nil {
			return false, err
		}
		if _, err := tx.Exec(ctx, `UPDATE public.media_file_trickplay SET work_revision = NULL WHERE media_file_id = $1`, fileID); err != nil {
			return false, fmt.Errorf("abandon trickplay upload: %w", err)
		}
		return true, nil
	})
}

// Park ends the claim of a file in a library that only imports sidecars and
// has no usable one, recording the fingerprint read and status. Published
// FFmpeg sheets of the file as it is now, in the store named storeIdentity,
// keep serving; anything else
// published (sheets of a sidecar since removed, or of an earlier version of
// the file) is queued for deletion, and the row waits for a scan to see its
// sidecars change (see Service.CheckSidecars) or for the library to generate.
func (r *Repository) Park(ctx context.Context, fileID int, leaseToken, storeIdentity string, check SidecarCheck) (bool, error) {
	return r.fenced(ctx, fileID, leaseToken, func(tx pgx.Tx, current fencedRow) (bool, error) {
		if current.workRevision != nil {
			if err := queueRevision(ctx, tx, fileID, *current.workRevision, nil); err != nil {
				return false, err
			}
		}
		if current.keepable && current.storeIdentity == storeIdentity {
			_, err := tx.Exec(ctx, `
				UPDATE public.media_file_trickplay
				SET state = 'ready', lease_owner = NULL, lease_expires_at = NULL, work_revision = NULL,
				    failure_count = 0, damaged_failures = 0, last_error = '',
				    `+recordCheckSQL+`, updated_at = now()
				WHERE media_file_id = $1`, fileID, check.Fingerprint, check.Status, check.Observed, check.Recipe)
			if err != nil {
				return false, fmt.Errorf("park trickplay work: %w", err)
			}
			return true, nil
		}
		if current.revision != nil {
			if err := queueRevision(ctx, tx, fileID, *current.revision, current.urlExpiresAt); err != nil {
				return false, err
			}
		}
		_, err := tx.Exec(ctx, `
			UPDATE public.media_file_trickplay
			SET state = 'pending', lease_owner = NULL, lease_expires_at = NULL, work_revision = NULL,
			    revision = NULL, published_recipe = NULL, published_expires_at = NULL,
			    failure_count = 0, damaged_failures = 0, last_error = '', available_at = 'infinity',
			    `+recordCheckSQL+`, updated_at = now()
			WHERE media_file_id = $1`, fileID, check.Fingerprint, check.Status, check.Observed, check.Recipe)
		if err != nil {
			return false, fmt.Errorf("park trickplay work: %w", err)
		}
		return true, nil
	})
}

// sidecarCheckFile is a queued file a scan's sidecar check looks at.
type sidecarCheckFile struct {
	id       int
	path     string
	observed *string
}

// sidecarCheckFiles returns the queued files of library folderID, in the
// folders dirs a scan read, whose sidecars it may have changed: those in a
// folder with sidecars (withSidecars, by position) and those that had
// sidecars, observed or evaluated. Include running jobs so a scan that
// sees the last sidecar disappear can supersede an upload in progress.
func (r *Repository) sidecarCheckFiles(ctx context.Context, folderID int, dirs []string, withSidecars []bool) ([]sidecarCheckFile, error) {
	// Restrict a subtree scan to the indexed path range covering its
	// directories before comparing exact parents. Full scans can still
	// use a hash join on the listing.
	if len(dirs) == 0 {
		return nil, nil
	}
	lower, upper := pathscope.DescendantRange(dirs[0])
	for _, dir := range dirs[1:] {
		lo, hi := pathscope.DescendantRange(dir)
		lower, upper = min(lower, lo), max(upper, hi)
	}
	rows, err := r.pool.Query(ctx, `
		SELECT t.media_file_id, mf.file_path, t.observed_sidecar_fp
		FROM unnest($2::text[], $3::boolean[]) AS d(dir, has_sidecars)
		JOIN public.media_files mf ON COALESCE(NULLIF(regexp_replace(mf.file_path, '/[^/]*$', ''), ''), '/') = d.dir
		JOIN public.media_file_trickplay t ON t.media_file_id = mf.id
		WHERE mf.media_folder_id = $1 AND mf.missing_since IS NULL
		  AND mf.file_path ~>=~ $4 AND mf.file_path ~<~ $5
		  AND (d.has_sidecars OR t.state = 'running' OR t.observed_sidecar_fp <> '' OR t.evaluated_sidecar_fp <> '')`,
		folderID, dirs, withSidecars, lower, upper)
	if err != nil {
		return nil, fmt.Errorf("list trickplay sidecar candidates: %w", err)
	}
	defer rows.Close()
	var files []sidecarCheckFile
	for rows.Next() {
		var f sidecarCheckFile
		if err := rows.Scan(&f.id, &f.path, &f.observed); err != nil {
			return nil, err
		}
		files = append(files, f)
	}
	return files, rows.Err()
}

// sidecarsChanged reports whether a scan saw fileID's sidecars differ from
// what its last attempt read, so a reconcile pass would requeue it.
func (r *Repository) sidecarsChanged(ctx context.Context, fileID int) (bool, error) {
	var changed bool
	err := r.pool.QueryRow(ctx, `
		SELECT COALESCE(observed_sidecar_fp <> evaluated_sidecar_fp, false)
		FROM public.media_file_trickplay WHERE media_file_id = $1`, fileID).Scan(&changed)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return changed, err
}

// RecordObservedSidecars records the sidecar fingerprints a scan saw. The
// reconcile pass requeues a finished or parked row whose fingerprint differs
// from the one its last attempt read; a running row is requeued after it
// finishes the same way.
func (r *Repository) RecordObservedSidecars(ctx context.Context, observed []SidecarObservation) error {
	ids := make([]int64, len(observed))
	fingerprints := make([]string, len(observed))
	for i, o := range observed {
		ids[i], fingerprints[i] = int64(o.FileID), o.Fingerprint
	}
	if _, err := r.pool.Exec(ctx, `
		UPDATE public.media_file_trickplay t SET observed_sidecar_fp = c.fp
		FROM unnest($1::bigint[], $2::text[]) AS c(id, fp)
		WHERE t.media_file_id = c.id AND t.observed_sidecar_fp IS DISTINCT FROM c.fp`, ids, fingerprints); err != nil {
		return fmt.Errorf("record observed trickplay sidecars: %w", err)
	}
	return nil
}
