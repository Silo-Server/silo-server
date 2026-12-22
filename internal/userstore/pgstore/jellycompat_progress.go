package pgstore

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

func (s *PostgresUserStore) setJellycompatProgress(ctx context.Context, tx pgx.Tx, profileID string, edit userstore.JellycompatProgressEdit) error {
	if _, err := tx.Exec(ctx, "SELECT set_config('silo.explicit_progress_event_time', 'on', true)"); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `INSERT INTO user_watch_progress
 (user_id, profile_id, media_item_id, position_seconds, duration_seconds, completed, updated_at, event_at, resume_at, last_file_id, last_file_position_seconds)
 SELECT $1,$2,$3,$4,$5,$6,GREATEST(statement_timestamp(), COALESCE((SELECT hidden_before + interval '1 second' FROM user_history_hidden_items WHERE user_id=$1 AND profile_id=$2 AND media_item_id=$3), statement_timestamp())),$7,statement_timestamp(),$8::int,$9::double precision
 ON CONFLICT(user_id,profile_id,media_item_id) DO UPDATE SET
 position_seconds=excluded.position_seconds, duration_seconds=excluded.duration_seconds,
 completed=excluded.completed, resume_at=clock_timestamp(), resume_session_id=NULL,
 last_file_id=COALESCE(excluded.last_file_id, user_watch_progress.last_file_id), last_file_position_seconds=excluded.last_file_position_seconds, updated_at=excluded.updated_at, event_at=excluded.event_at`,
		s.userID, profileID, edit.MediaItemID, edit.PositionSeconds, edit.DurationSeconds, edit.Completed, edit.EventAt.UTC(),
		edit.FileID, edit.FilePositionSeconds)
	if err != nil {
		return err
	}
	return nil
}

func (s *PostgresUserStore) ListJellycompatProgressDates(ctx context.Context, profileID string, ids []string) (map[string]string, error) {
	rows, err := s.pool.Query(ctx, `SELECT media_item_id, event_at FROM user_watch_progress WHERE user_id=$1 AND profile_id=$2 AND media_item_id=ANY($3)`, s.userID, profileID, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	dates := make(map[string]string)
	for rows.Next() {
		var id string
		var date time.Time
		if err := rows.Scan(&id, &date); err != nil {
			return nil, err
		}
		dates[id] = date.UTC().Format(time.RFC3339Nano)
	}
	return dates, rows.Err()
}

// ListJellycompatPlayedByDate implements userstore.JellycompatPlayedByDateLister
// with the same type and library pre-filter as ListProgressFiltered.
func (s *PostgresUserStore) ListJellycompatPlayedByDate(ctx context.Context, profileID string, types []string, libraryID *int, ascending bool, limit, offset int) ([]userstore.WatchProgress, error) {
	direction := "DESC"
	if ascending {
		direction = "ASC"
	}
	filter, args := buildProgressCatalogFilter(types, libraryID, []any{s.userID, profileID})
	args = append(args, limit, offset)
	query := progressListSelect + progressStatusPredicate("completed") + filter + fmt.Sprintf(`
		ORDER BY event_at %[1]s, media_item_id %[1]s
		LIMIT $%[2]d OFFSET $%[3]d`, direction, len(args)-1, len(args))
	return s.queryProgressRows(ctx, query, args...)
}

func (s *PostgresUserStore) ApplyJellycompatProgress(ctx context.Context, profileID string, edit userstore.JellycompatProgressEdit) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if edit.ClearWatched {
		if err := s.clearWatchedState(ctx, tx, profileID, []string{edit.MediaItemID}, time.Now().UTC()); err != nil {
			return err
		}
	}
	if edit.History != nil {
		// The played mark is idempotent, as on the mark-played path: a leaf
		// that is already completed gets no new history row.
		entry := *edit.History
		entry.ProfileID, entry.MediaItemID = profileID, edit.MediaItemID
		target := userstore.MarkWatchedTarget{MediaItemID: edit.MediaItemID, DurationSeconds: edit.DurationSeconds, EventAt: &edit.EventAt}
		if _, err := s.markWatchedBatchTx(ctx, tx, profileID, []userstore.MarkWatchedTarget{target}, []userstore.WatchHistoryEntry{entry}, nil, false); err != nil {
			return err
		}
	}
	if err := s.setJellycompatProgress(ctx, tx, profileID, edit); err != nil {
		return err
	}
	if edit.IsFavorite != nil {
		if err := s.setJellycompatFavorite(ctx, tx, profileID, edit.MediaItemID, *edit.IsFavorite); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

func (s *PostgresUserStore) setJellycompatFavorite(ctx context.Context, tx pgx.Tx, profileID, itemID string, favorite bool) error {
	var err error
	if favorite {
		at := time.Now().UTC()
		_, err = tx.Exec(ctx, `
			WITH inserted AS (
				INSERT INTO user_favorites (user_id, profile_id, media_item_id, added_at)
				VALUES ($1, $2, $3, $4)
				ON CONFLICT DO NOTHING
				RETURNING media_item_id
			)
			UPDATE watch_provider_list_items w
			SET local_present = true,
				last_seen_local_at = GREATEST(COALESCE(w.last_seen_local_at, $4), $4),
				last_error = '',
				updated_at = now()
			FROM watch_provider_connections c, inserted i
			WHERE w.connection_id = c.id
			  AND c.user_id = $1
			  AND c.profile_id = $2
			  AND w.list_kind = 'favorites'
			  AND w.media_item_id = i.media_item_id`,
			s.userID, profileID, itemID, at)
	} else {
		_, err = tx.Exec(ctx, `
			WITH deleted AS (
				DELETE FROM user_favorites
				WHERE user_id = $1 AND profile_id = $2 AND media_item_id = $3
				RETURNING media_item_id
			)
			UPDATE watch_provider_list_items w
			SET local_present = false,
				last_removed_local_at = GREATEST(now(), w.last_exported_at),
				last_error = '',
				updated_at = now()
			FROM watch_provider_connections c, deleted d
			WHERE w.connection_id = c.id
			  AND c.user_id = $1
			  AND c.profile_id = $2
			  AND w.list_kind = 'favorites'
			  AND w.media_item_id = d.media_item_id`,
			s.userID, profileID, itemID)
	}
	return err
}
