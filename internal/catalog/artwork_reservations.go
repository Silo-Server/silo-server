package catalog

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/artworkkey"
)

// ArtworkRevisionLease is how long a collector worker's claim on a queued
// revision stays valid. The collector treats a claim older than this as free
// and takes the row over, and a reservation does the same, so both read this
// one length.
const ArtworkRevisionLease = 15 * time.Minute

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

// DeleteAbandonedImage removes a failed upload only while its collection is
// still gone. A selective restore can reuse both the ID and the image keys.
// It takes the same reservation lock before writing and holds it through the
// collection insert. Leave a busy revision to the collector, and keep the
// reservation intact in case storage deletion fails.
func (r *LibraryCollectionRepository) DeleteAbandonedImage(ctx context.Context, id, original string, remove func(context.Context, []string) (int, error)) error {
	return pgx.BeginTxFunc(ctx, r.pool, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		var keys []string
		err := tx.QueryRow(ctx, `
			SELECT object_keys FROM public.artwork_revision_gc_candidates
			WHERE original_path = $1 AND locked_at IS NULL AND deleted_at IS NULL
			FOR UPDATE SKIP LOCKED`, original).Scan(&keys)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		// Read in a new snapshot after acquiring the lock, so a restore
		// that committed during the lock query is visible too.
		var restored bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM library_collections WHERE id = $1)`, id).Scan(&restored); err != nil {
			return err
		}
		if restored || len(keys) == 0 {
			return nil
		}
		_, err = remove(ctx, keys)
		return err
	})
}

// Reserve queues original, with the exact keys the upload will write, at the
// retention deadline from now. A path already queued starts over under the new
// keys, including one whose objects the collector deleted. It reports held when
// a collector worker is processing the path (its claim is younger than
// ArtworkRevisionLease), since it may be deleting objects the upload would
// write; nothing changes then and the upload must wait. A claim older than the
// lease belongs to a worker that died, and the reservation takes the row over.
//
// The row is locked while it is read and written, so a worker cannot lease it
// between the check and the write. The lock is taken without waiting: a row
// that another transaction holds, such as a collector pass deleting storage
// objects or a second reservation, also reports held at once. A path with no
// row yet can be inserted by two reservations at once; the second waits at most
// 50 ms for the first and then reports held. The caller retries
// later, and no request waits on a held lock.
func (r *ArtworkReservations) Reserve(ctx context.Context, original, imageType string, keys []string) (held bool, err error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("beginning artwork reservation: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	held, err = ReserveArtworkInTx(ctx, tx, original, imageType, keys)
	if err != nil || held {
		return held, err
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("committing artwork reservation: %w", err)
	}
	return false, nil
}

// ReserveArtworkInTx is Reserve inside the caller's transaction, for a caller
// that cannot take a second pool connection while it holds one. It runs in a
// savepoint, so a held answer or a failed statement leaves tx usable and
// unchanged. The reservation commits and rolls back with tx: the row lock it
// takes on an existing path lasts until tx ends, which keeps the collector off
// the path, but a tx that never commits leaves no record for the collector to
// reclaim objects written meanwhile.
func ReserveArtworkInTx(ctx context.Context, tx pgx.Tx, original, imageType string, keys []string) (held bool, err error) {
	if original == "" || len(keys) == 0 {
		return false, errors.New("reserving artwork: a path and its keys are required")
	}
	sp, err := tx.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("beginning artwork reservation: %w", err)
	}
	defer func() { _ = sp.Rollback(ctx) }()
	held, err = reserveArtwork(ctx, sp, original, imageType, keys)
	if err != nil || held {
		return held, err
	}
	if err := sp.Commit(ctx); err != nil {
		return false, fmt.Errorf("releasing artwork reservation savepoint: %w", err)
	}
	return false, nil
}

func reserveArtwork(ctx context.Context, tx pgx.Tx, original, imageType string, keys []string) (held bool, err error) {
	err = tx.QueryRow(ctx, `
		SELECT locked_at IS NOT NULL AND locked_at >= NOW() - make_interval(secs => $2::double precision)
		FROM public.artwork_revision_gc_candidates
		WHERE original_path = $1
		FOR UPDATE NOWAIT
	`, original, ArtworkRevisionLease.Seconds()).Scan(&held)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
	case isLockNotAvailable(err):
		return true, nil
	case err != nil:
		return false, fmt.Errorf("checking artwork reservation: %w", err)
	case held:
		return true, nil
	}
	// With no visible row, the insert can still wait on another transaction's
	// uncommitted insert of the same path, which the read above cannot see. The
	// timeout answers that wait as held too. It lasts to the end of the
	// transaction, so the caller's own setting comes back after the insert.
	var callerTimeout string
	if err := tx.QueryRow(ctx, `SELECT current_setting('lock_timeout')`).Scan(&callerTimeout); err != nil {
		return false, fmt.Errorf("reading the lock timeout: %w", err)
	}
	if _, err := tx.Exec(ctx, `SELECT set_config('lock_timeout', '50ms', true)`); err != nil {
		return false, fmt.Errorf("bounding artwork reservation wait: %w", err)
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
		if isLockNotAvailable(err) {
			return true, nil
		}
		return false, fmt.Errorf("reserving artwork %s: %w", original, err)
	}
	if _, err := tx.Exec(ctx, `SELECT set_config('lock_timeout', $1, true)`, callerTimeout); err != nil {
		return false, fmt.Errorf("restoring the lock timeout: %w", err)
	}
	return false, nil
}

// lockNotAvailableCode is the SQLSTATE of a lock the statement could not take:
// a FOR UPDATE NOWAIT that found its row locked, or a wait that outlasted
// lock_timeout.
const lockNotAvailableCode = "55P03"

func isLockNotAvailable(err error) bool {
	pgErr, ok := errors.AsType[*pgconn.PgError](err)
	return ok && pgErr.Code == lockNotAvailableCode
}
