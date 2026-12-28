package audiobooks

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/audiobooks/abs"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
	"github.com/Silo-Server/silo-server/internal/watchstate"
)

// ABSProgressStore implements abs.ProgressStore directly against the
// user_watch_progress table using a shared pgxpool. Using the pool directly
// (rather than the per-user-scoped PostgresUserStore) lets us query by
// (user_id, profile_id) without needing a ForUser call, which would require
// knowing the integer user_id at construction time. The ABS handlers carry
// user_id as a string and resolve it inline here.
type ABSProgressStore struct {
	Pool *pgxpool.Pool
	// CompletionObserver hears about a book an Audiobookshelf client finished.
	// Optional.
	CompletionObserver watchstate.CompletionObserver
}

var (
	_ abs.ProgressStore              = (*ABSProgressStore)(nil)
	_ abs.FinishedProgressRangeStore = (*ABSProgressStore)(nil)
)

// progressSelect reads one progress row as scanProgress expects it.
const progressSelect = `
		SELECT media_item_id, position_seconds, duration_seconds, completed,
		       updated_at, COALESCE(hide_from_continue, FALSE)
		FROM user_watch_progress
		WHERE user_id = $1 AND profile_id = $2 AND media_item_id = $3`

// scanProgress scans a progressSelect row; (nil, nil) when there is none.
// The caller sets UserID and ProfileID.
func scanProgress(row pgx.Row) (*abs.ProgressRow, error) {
	var p abs.ProgressRow
	err := row.Scan(&p.ContentID, &p.CurrentSeconds, &p.DurationSeconds, &p.IsFinished, &p.UpdatedAt, &p.HideFromContinue)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("abs_progress_store: get progress: %w", err)
	}
	p.ProgressPct = progressFraction(p.CurrentSeconds, p.DurationSeconds, p.IsFinished)
	return &p, nil
}

// GetProgress returns the progress row for (userID, profileID, contentID).
// Returns (nil, nil) when no row exists.
func (s *ABSProgressStore) GetProgress(ctx context.Context, userID, profileID, contentID string) (*abs.ProgressRow, error) {
	uid, err := strconv.Atoi(userID)
	if err != nil {
		return nil, fmt.Errorf("abs_progress_store: invalid user_id %q: %w", userID, err)
	}
	row, err := scanProgress(s.Pool.QueryRow(ctx, progressSelect, uid, profileID, contentID))
	if row != nil {
		row.UserID, row.ProfileID = userID, profileID
	}
	return row, err
}

// ListProgressForAudiobooks returns all progress rows for (userID, profileID)
// that join to media_items with type = 'audiobook' in at least one library, so
// books held through the file removal grace don't use up the limit. Ordered by
// updated_at DESC, capped at limit rows.
func (s *ABSProgressStore) ListProgressForAudiobooks(ctx context.Context, userID, profileID string, limit int) ([]abs.ProgressRow, error) {
	uid, err := strconv.Atoi(userID)
	if err != nil {
		return nil, fmt.Errorf("abs_progress_store: invalid user_id %q: %w", userID, err)
	}
	if limit <= 0 {
		limit = 500
	}
	rows, err := s.Pool.Query(ctx, `
		SELECT wp.media_item_id,
		       wp.position_seconds,
		       wp.duration_seconds,
		       wp.completed,
		       wp.updated_at,
		       COALESCE(wp.hide_from_continue, FALSE)
		FROM user_watch_progress wp
		JOIN media_items mi ON mi.content_id = wp.media_item_id
		WHERE wp.user_id = $1
		  AND wp.profile_id = $2
		  AND mi.type = 'audiobook'
		  AND `+catalog.InSomeLibraryWhere("mi.content_id")+`
		ORDER BY wp.updated_at DESC
		LIMIT $3`,
		uid, profileID, limit,
	)
	if err != nil {
		return nil, fmt.Errorf("abs_progress_store: list progress: %w", err)
	}
	defer rows.Close()

	var result []abs.ProgressRow
	for rows.Next() {
		var p abs.ProgressRow
		var updatedAt time.Time
		if err := rows.Scan(
			&p.ContentID,
			&p.CurrentSeconds,
			&p.DurationSeconds,
			&p.IsFinished,
			&updatedAt,
			&p.HideFromContinue,
		); err != nil {
			return nil, fmt.Errorf("abs_progress_store: scan progress row: %w", err)
		}
		p.UserID = userID
		p.ProfileID = profileID
		p.UpdatedAt = updatedAt
		p.ProgressPct = progressFraction(p.CurrentSeconds, p.DurationSeconds, p.IsFinished)
		result = append(result, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("abs_progress_store: iterate progress rows: %w", err)
	}
	return result, nil
}

// ListFinishedProgressInRange returns all finished audiobook progress rows for
// (userID, profileID) whose updated_at falls in [from, before), without the
// default row cap.
func (s *ABSProgressStore) ListFinishedProgressInRange(ctx context.Context, userID, profileID string, from, before time.Time) ([]abs.ProgressRow, error) {
	uid, err := strconv.Atoi(userID)
	if err != nil {
		return nil, fmt.Errorf("abs_progress_store: invalid user_id %q: %w", userID, err)
	}
	rows, err := s.Pool.Query(ctx, `
		SELECT wp.media_item_id,
		       wp.position_seconds,
		       wp.duration_seconds,
		       wp.completed,
		       wp.updated_at,
		       COALESCE(wp.hide_from_continue, FALSE)
		FROM user_watch_progress wp
		JOIN media_items mi ON mi.content_id = wp.media_item_id
		WHERE wp.user_id = $1
		  AND wp.profile_id = $2
		  AND mi.type = 'audiobook'
		  AND wp.completed = TRUE
		  AND wp.updated_at >= $3
		  AND wp.updated_at < $4
		  AND `+catalog.InSomeLibraryWhere("mi.content_id")+`
		ORDER BY wp.updated_at DESC`,
		uid, profileID, from, before,
	)
	if err != nil {
		return nil, fmt.Errorf("abs_progress_store: list finished progress in range: %w", err)
	}
	defer rows.Close()
	var result []abs.ProgressRow
	for rows.Next() {
		var p abs.ProgressRow
		var updatedAt time.Time
		if err := rows.Scan(&p.ContentID, &p.CurrentSeconds, &p.DurationSeconds, &p.IsFinished, &updatedAt, &p.HideFromContinue); err != nil {
			return nil, fmt.Errorf("abs_progress_store: scan finished progress row: %w", err)
		}
		p.UserID = userID
		p.ProfileID = profileID
		p.UpdatedAt = updatedAt
		p.ProgressPct = progressFraction(p.CurrentSeconds, p.DurationSeconds, p.IsFinished)
		result = append(result, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("abs_progress_store: iterate finished progress rows: %w", err)
	}
	return result, nil
}

// ApplyProgress applies one Audiobookshelf progress update
// (abs.ApplyProgressPatch) and returns the row it leaves, or nil when a guard
// in the patch skipped it. It runs under the profile's history-cutoff lock,
// which a reset also takes, so concurrent updates (two first syncs on
// different servers) and a concurrent reset apply one after the other.
func (s *ABSProgressStore) ApplyProgress(ctx context.Context, p abs.ProgressPatch) (*abs.ProgressRow, error) {
	uid, err := strconv.Atoi(p.UserID)
	if err != nil {
		return nil, fmt.Errorf("abs_progress_store: invalid user_id %q: %w", p.UserID, err)
	}
	tx, err := s.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return nil, fmt.Errorf("abs_progress_store: begin progress update: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := pgstore.LockHistoryCutoff(ctx, tx, uid, p.ProfileID); err != nil {
		return nil, fmt.Errorf("abs_progress_store: lock progress cutoff: %w", err)
	}
	// hidden_before is how far native reads hide this book's progress;
	// updated_at is when the latest reset or hide raised it.
	var hiddenBefore, resetAt *time.Time
	err = tx.QueryRow(ctx, `
		SELECT hidden_before, updated_at FROM user_history_hidden_items
		WHERE user_id = $1 AND profile_id = $2 AND media_item_id = $3`,
		uid, p.ProfileID, p.ContentID,
	).Scan(&hiddenBefore, &resetAt)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("abs_progress_store: read progress cutoff: %w", err)
	}
	if !p.NotResetSince.IsZero() && resetAt != nil && !resetAt.Before(p.NotResetSince) {
		return nil, nil
	}
	if p.RequireOpenSessionID != "" {
		var isOpen bool
		err := tx.QueryRow(ctx, `
			SELECT closed_at IS NULL
			FROM abs_playback_sessions
			WHERE id = $1 AND user_id = $2 AND profile_id = $3
			FOR SHARE`, p.RequireOpenSessionID, uid, p.ProfileID).Scan(&isOpen)
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && !isOpen) {
			return nil, nil
		}
		if err != nil {
			return nil, fmt.Errorf("abs_progress_store: check open session: %w", err)
		}
	}
	cur, err := scanProgress(tx.QueryRow(ctx, progressSelect+` FOR UPDATE`, uid, p.ProfileID, p.ContentID))
	if err != nil {
		return nil, err
	}
	if cur != nil {
		cur.UserID, cur.ProfileID = p.UserID, p.ProfileID
	}
	if p.SkipIfStoredNewer && cur != nil && !p.LastUpdate.IsZero() && cur.UpdatedAt.After(p.LastUpdate) {
		return nil, nil
	}
	next := abs.ApplyProgressPatch(cur, p)
	// Finished rows hold no resume point (position_seconds = 0), the same
	// invariant as the native write paths, so a finished book never shows
	// up in a position-based Continue Watching read.
	if next.IsFinished {
		next.CurrentSeconds = 0
	}
	// Preserve a valid client LastUpdate even on initial creation so an
	// earlier offline session uploaded first does not stamp time.Now() and
	// block a newer offline session uploaded next. Clamp to now so clients
	// cannot poison future updates with far-future timestamps.
	now := time.Now()
	next.UpdatedAt = p.LastUpdate
	if next.UpdatedAt.IsZero() || next.UpdatedAt.After(now) {
		next.UpdatedAt = now
	}
	// A reset can cover an imported play; advance by Postgres timestamptz
	// resolution (1µs) rather than 1s so immediate post-reset updates are not
	// rejected as older by SkipIfStoredNewer.
	if hiddenBefore != nil && !next.UpdatedAt.After(*hiddenBefore) {
		next.UpdatedAt = hiddenBefore.Add(time.Microsecond)
	}
	next.ProgressPct = progressFraction(next.CurrentSeconds, next.DurationSeconds, next.IsFinished)
	if _, err := tx.Exec(ctx, `
		INSERT INTO user_watch_progress
		  (user_id, profile_id, media_item_id, position_seconds, duration_seconds, completed,
		   hide_from_continue, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		ON CONFLICT (user_id, profile_id, media_item_id) DO UPDATE SET
		  position_seconds   = EXCLUDED.position_seconds,
		  duration_seconds   = EXCLUDED.duration_seconds,
		  completed          = EXCLUDED.completed,
		  hide_from_continue = EXCLUDED.hide_from_continue,
		  last_file_position_seconds = NULL,
		  updated_at         = EXCLUDED.updated_at`,
		uid, p.ProfileID, p.ContentID, next.CurrentSeconds, next.DurationSeconds, next.IsFinished,
		next.HideFromContinue, next.UpdatedAt,
	); err != nil {
		return nil, fmt.Errorf("abs_progress_store: write progress: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("abs_progress_store: commit progress update: %w", err)
	}
	if s.CompletionObserver != nil && next.IsFinished && (cur == nil || !cur.IsFinished) {
		s.CompletionObserver.HandleWatchedCompleted(ctx, uid, p.ProfileID, []string{p.ContentID})
	}
	return &next, nil
}

// progressFraction is a row's progress between 0 and 1. A finished row is 1:
// it stores no position.
func progressFraction(position, duration float64, finished bool) float64 {
	switch {
	case finished:
		return 1
	case duration > 0:
		return min(max(position/duration, 0), 1)
	default:
		return 0
	}
}

// isUUID reports whether s is a UUID, as every mediaProgress id is.
func isUUID(s string) bool {
	return uuid.Validate(s) == nil
}

// ResolveProgressID returns the book whose progress row has the
// Audiobookshelf mediaProgress id (abs.ProgressID) id, or "" when the profile
// has no such row. The id is a hash of the row's key, so it is matched
// against the profile's audiobook rows.
func (s *ABSProgressStore) ResolveProgressID(ctx context.Context, userID, profileID, id string) (string, error) {
	if !isUUID(id) {
		return "", nil
	}
	uid, err := strconv.Atoi(userID)
	if err != nil {
		return "", fmt.Errorf("abs_progress_store: invalid user_id %q: %w", userID, err)
	}
	rows, err := s.Pool.Query(ctx, `
		SELECT wp.media_item_id
		FROM user_watch_progress wp
		JOIN media_items mi ON mi.content_id = wp.media_item_id
		WHERE wp.user_id = $1 AND wp.profile_id = $2 AND mi.type = 'audiobook'`,
		uid, profileID,
	)
	if err != nil {
		return "", fmt.Errorf("abs_progress_store: resolve progress id: %w", err)
	}
	contentIDs, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return "", fmt.Errorf("abs_progress_store: resolve progress id: %w", err)
	}
	for _, contentID := range contentIDs {
		if abs.ProgressID(userID, profileID, contentID) == id {
			return contentID, nil
		}
	}
	return "", nil
}

// DeleteProgress clears progress and completion without deleting history.
// Used by the ABS "Reset Progress" / clear-progress affordance. The history
// cutoff keeps native reads from restoring completion from a retained play.
func (s *ABSProgressStore) DeleteProgress(ctx context.Context, userID, profileID, contentID string) error {
	uid, err := strconv.Atoi(userID)
	if err != nil {
		return fmt.Errorf("abs_progress_store: invalid user id %q: %w", userID, err)
	}
	store, err := pgstore.NewPostgresProvider(s.Pool).ForUser(ctx, uid)
	if err != nil {
		return fmt.Errorf("abs_progress_store: open user store: %w", err)
	}
	if err := store.ClearWatchedState(ctx, profileID, []string{contentID}, time.Now().UTC()); err != nil {
		return fmt.Errorf("abs_progress_store: delete progress: %w", err)
	}
	return nil
}

// SetHideFromContinue sets the hide_from_continue flag for the given
// progress row. Idempotent on missing-row.
func (s *ABSProgressStore) SetHideFromContinue(ctx context.Context, userID, profileID, contentID string, hide bool) error {
	uid, err := strconv.Atoi(userID)
	if err != nil {
		return fmt.Errorf("abs_progress_store: invalid user id %q: %w", userID, err)
	}
	if _, err := s.Pool.Exec(ctx, `
		UPDATE user_watch_progress
		SET hide_from_continue = $4
		WHERE user_id = $1 AND profile_id = $2 AND media_item_id = $3`,
		uid, profileID, contentID, hide,
	); err != nil {
		return fmt.Errorf("abs_progress_store: set hide_from_continue: %w", err)
	}
	return nil
}

// SetSeriesHiddenFromContinue adds the series to, or removes it from, the
// profile's series hidden from Audiobookshelf's Continue Series shelf. It
// reports whether the set changed.
func (s *ABSProgressStore) SetSeriesHiddenFromContinue(ctx context.Context, userID, profileID, seriesID string, hide bool) (bool, error) {
	uid, err := strconv.Atoi(userID)
	if err != nil {
		return false, fmt.Errorf("abs_progress_store: invalid user id %q: %w", userID, err)
	}
	query := `INSERT INTO abs_hidden_continue_series (user_id, profile_id, series_id)
		VALUES ($1, $2, $3) ON CONFLICT DO NOTHING`
	if !hide {
		query = `DELETE FROM abs_hidden_continue_series
		WHERE user_id = $1 AND profile_id = $2 AND series_id = $3`
	}
	tag, err := s.Pool.Exec(ctx, query, uid, profileID, seriesID)
	if err != nil {
		return false, fmt.Errorf("abs_progress_store: set series hidden from continue: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// ListSeriesHiddenFromContinue returns the series ids the profile removed
// from the Continue Series shelf, oldest first.
func (s *ABSProgressStore) ListSeriesHiddenFromContinue(ctx context.Context, userID, profileID string) ([]string, error) {
	uid, err := strconv.Atoi(userID)
	if err != nil {
		return nil, fmt.Errorf("abs_progress_store: invalid user id %q: %w", userID, err)
	}
	rows, err := s.Pool.Query(ctx, `
		SELECT series_id FROM abs_hidden_continue_series
		WHERE user_id = $1 AND profile_id = $2
		ORDER BY hidden_at, series_id`, uid, profileID)
	if err != nil {
		return nil, fmt.Errorf("abs_progress_store: list series hidden from continue: %w", err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("abs_progress_store: list series hidden from continue: %w", err)
	}
	return ids, nil
}
