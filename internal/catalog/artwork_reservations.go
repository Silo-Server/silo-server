package catalog

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/artworkkey"
)

// ArtworkReservations queues the exact objects of an artwork revision in the
// artwork revision collector before they are written. If the upload dies before
// a row names the revision, the collector deletes the objects after the
// replaced-art retention; a row that names the revision keeps them.
type ArtworkReservations struct {
	pool *pgxpool.Pool
}

// NewArtworkReservations returns the reservations kept in pool's collector
// queue.
func NewArtworkReservations(pool *pgxpool.Pool) *ArtworkReservations {
	return &ArtworkReservations{pool: pool}
}

// Reserve queues original, with the exact keys the upload will write, at the
// retention deadline from now. A path already queued starts over under the new
// keys, including one whose objects the collector deleted. It reports held when
// a collector worker is processing the path, since it may be deleting objects
// the upload would write; nothing changes then and the upload must wait.
//
// The row is locked while it is read and written, so a worker cannot lease it
// between the check and the write. The lock is taken without waiting: a row
// that another transaction holds, such as a collector pass deleting storage
// objects or a second reservation, also reports held at once. The caller
// retries later, and no request waits on a long-held lock.
func (r *ArtworkReservations) Reserve(ctx context.Context, original, imageType string, keys []string) (held bool, err error) {
	if original == "" || len(keys) == 0 {
		return false, errors.New("reserving artwork: a path and its keys are required")
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("beginning artwork reservation: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	err = tx.QueryRow(ctx, `
		SELECT locked_at IS NOT NULL
		FROM public.artwork_revision_gc_candidates
		WHERE original_path = $1
		FOR UPDATE NOWAIT
	`, original).Scan(&held)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
	case isLockNotAvailable(err):
		return true, nil
	case err != nil:
		return false, fmt.Errorf("checking artwork reservation: %w", err)
	case held:
		return true, nil
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO public.artwork_revision_gc_candidates (
			original_path, image_type, object_keys, not_before, next_attempt_at
		) VALUES (
			$1, $2, $3,
			NOW() + make_interval(secs => $4::double precision),
			NOW() + make_interval(secs => $4::double precision)
		)
		ON CONFLICT (original_path) DO UPDATE SET
			image_type = EXCLUDED.image_type,
			object_keys = EXCLUDED.object_keys,
			not_before = EXCLUDED.not_before,
			next_attempt_at = EXCLUDED.next_attempt_at,
			attempt_count = 0,
			locked_at = NULL,
			locked_by = '',
			last_error = '',
			deleted_at = NULL,
			updated_at = NOW()
	`, original, imageType, keys, artworkkey.ReplacedRetention.Seconds()); err != nil {
		return false, fmt.Errorf("reserving artwork %s: %w", original, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("committing artwork reservation: %w", err)
	}
	return false, nil
}

// lockNotAvailableCode is the SQLSTATE of a FOR UPDATE NOWAIT that found its
// row locked by another transaction.
const lockNotAvailableCode = "55P03"

func isLockNotAvailable(err error) bool {
	pgErr, ok := errors.AsType[*pgconn.PgError](err)
	return ok && pgErr.Code == lockNotAvailableCode
}
