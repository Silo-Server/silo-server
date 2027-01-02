package pgstore

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

// --- Favorites ---

func (s *PostgresUserStore) AddFavorite(ctx context.Context, profileID, mediaItemID string) (bool, error) {
	return s.AddFavoriteAt(ctx, profileID, mediaItemID, time.Now().UTC())
}

func (s *PostgresUserStore) AddFavoriteAt(ctx context.Context, profileID, mediaItemID string, addedAt time.Time) (bool, error) {
	return s.addFavorite(ctx, profileID, mediaItemID, addedAt, false)
}

func (s *PostgresUserStore) AddSyncedFavorite(ctx context.Context, profileID, mediaItemID string, addedAt time.Time) (bool, error) {
	return s.addFavorite(ctx, profileID, mediaItemID, addedAt, true)
}

func (s *PostgresUserStore) addFavorite(ctx context.Context, profileID, mediaItemID string, addedAt time.Time, imported bool) (bool, error) {
	at := addedAt.UTC()
	var added bool
	err := s.pool.QueryRow(ctx, `
		WITH inserted AS (
			INSERT INTO user_favorites (user_id, profile_id, media_item_id, added_at)
			VALUES ($1, $2, $3, $4)
			ON CONFLICT DO NOTHING
			RETURNING media_item_id
		),
		synced AS (
			UPDATE watch_provider_list_items w
			SET local_present = true,
				last_seen_local_at = GREATEST(COALESCE(w.last_seen_local_at, $4), $4),
				last_error = '',
				updated_at = now()
			FROM watch_provider_connections c, inserted i
			WHERE NOT $5::boolean
			  AND w.connection_id = c.id
			  AND c.user_id = $1
			  AND c.profile_id = $2
			  AND w.list_kind = 'favorites'
			  AND w.media_item_id = i.media_item_id
		)
		SELECT EXISTS(SELECT 1 FROM inserted)`,
		s.userID, profileID, mediaItemID, at, imported,
	).Scan(&added)
	if err != nil {
		return false, err
	}
	return added, nil
}

func (s *PostgresUserStore) RemoveFavorite(ctx context.Context, profileID, mediaItemID string) (bool, error) {
	return s.removeFavorite(ctx, profileID, mediaItemID, nil)
}

func (s *PostgresUserStore) RemoveSyncedFavorite(ctx context.Context, profileID, mediaItemID, connectionID string) (bool, error) {
	return s.removeFavorite(ctx, profileID, mediaItemID, &connectionID)
}

// removeFavorite records a local removal on all connections. When connectionID
// identifies the provider that removed the item, acknowledge its absence in
// the same write as the local deletion.
func (s *PostgresUserStore) removeFavorite(ctx context.Context, profileID, mediaItemID string, connectionID *string) (bool, error) {
	var removed bool
	err := s.pool.QueryRow(ctx, `
		WITH deleted AS (
			DELETE FROM user_favorites
			WHERE user_id = $1 AND profile_id = $2 AND media_item_id = $3
			RETURNING media_item_id
		),
		synced AS (
			UPDATE watch_provider_list_items w
			SET local_present = false,
				remote_present = $4::uuid IS NULL AND w.remote_present,
				last_removed_remote_at = CASE WHEN $4::uuid IS NOT NULL THEN now() ELSE w.last_removed_remote_at END,
				last_removed_local_at = CASE WHEN $4::uuid IS NULL THEN GREATEST(now(), w.last_exported_at) END,
				last_error = '',
				updated_at = now()
			FROM watch_provider_connections c, deleted d
			WHERE w.connection_id = c.id
			  AND c.user_id = $1
			  AND c.profile_id = $2
			  AND ($4::uuid IS NULL OR c.id = $4::uuid)
			  AND w.list_kind = 'favorites'
			  AND w.media_item_id = d.media_item_id
		)
		SELECT EXISTS(SELECT 1 FROM deleted)`,
		s.userID, profileID, mediaItemID, connectionID,
	).Scan(&removed)
	if err != nil {
		return false, err
	}
	return removed, nil
}

func (s *PostgresUserStore) ListFavorites(ctx context.Context, profileID string, limit, offset int) ([]userstore.Favorite, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT profile_id, media_item_id, added_at FROM user_favorites
		 WHERE user_id = $1 AND profile_id = $2 ORDER BY added_at DESC LIMIT $3 OFFSET $4`,
		s.userID, profileID, limit, offset,
	)
	if err != nil {
		return nil, fmt.Errorf("listing favorites: %w", err)
	}
	defer rows.Close()

	var favorites []userstore.Favorite
	for rows.Next() {
		var f userstore.Favorite
		var addedAt time.Time
		if err := rows.Scan(&f.ProfileID, &f.MediaItemID, &addedAt); err != nil {
			return nil, fmt.Errorf("scanning favorite row: %w", err)
		}
		f.AddedAt = timeToString(addedAt)
		favorites = append(favorites, f)
	}
	return favorites, rows.Err()
}

// ListFavoritesPage pages by keyset over (added_at DESC, media_item_id DESC).
// Page rows retain the full stored timestamp precision for the next cursor.
// Comparing the raw column lets the profile/added_at index serve the order;
// the API formats visible instants separately.
func (s *PostgresUserStore) ListFavoritesPage(ctx context.Context, profileID string, after *userstore.ListKey, limit int) ([]userstore.Favorite, error) {
	query, args, err := s.listKeysetQuery(`SELECT profile_id, media_item_id, added_at FROM user_favorites`, profileID, after, limit)
	if err != nil {
		return nil, err
	}
	rows, err := s.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("listing favorites page: %w", err)
	}
	defer rows.Close()

	var favorites []userstore.Favorite
	for rows.Next() {
		var f userstore.Favorite
		var addedAt time.Time
		if err := rows.Scan(&f.ProfileID, &f.MediaItemID, &addedAt); err != nil {
			return nil, fmt.Errorf("scanning favorite row: %w", err)
		}
		f.AddedAt = addedAt.UTC().Format(time.RFC3339Nano)
		favorites = append(favorites, f)
	}
	return favorites, rows.Err()
}

// listKeysetQuery completes a personal-list SELECT with the profile
// predicate, the keyset predicate for after (when set), the fixed
// (added_at DESC, media_item_id DESC) order and the limit.
func (s *PostgresUserStore) listKeysetQuery(selectClause, profileID string, after *userstore.ListKey, limit int) (string, []any, error) {
	args := []any{s.userID, profileID}
	query := selectClause + `
		 WHERE user_id = $1 AND profile_id = $2`
	if after != nil {
		addedAt, err := time.Parse(time.RFC3339Nano, after.AddedAt)
		if err != nil {
			return "", nil, fmt.Errorf("parsing list key: %w", err)
		}
		args = append(args, addedAt, after.MediaItemID)
		query += fmt.Sprintf(`
		 AND (added_at, media_item_id) < ($%d::timestamptz, $%d)`, len(args)-1, len(args))
	}
	args = append(args, limit)
	query += fmt.Sprintf(`
		 ORDER BY added_at DESC, media_item_id DESC
		 LIMIT $%d`, len(args))
	return query, args, nil
}

func (s *PostgresUserStore) IsFavorite(ctx context.Context, profileID, mediaItemID string) (bool, error) {
	var count int
	err := s.pool.QueryRow(ctx, isFavoriteSQL, s.userID, profileID, mediaItemID).Scan(&count)
	return count > 0, err
}

// isFavoriteSQL and inWatchlistSQL count one item's row: $1 user, $2
// profile, $3 media item.
const (
	isFavoriteSQL  = `SELECT COUNT(*) FROM user_favorites WHERE user_id = $1 AND profile_id = $2 AND media_item_id = $3`
	inWatchlistSQL = `SELECT COUNT(*) FROM user_watchlist WHERE user_id = $1 AND profile_id = $2 AND media_item_id = $3`
)

func (s *PostgresUserStore) GetFavorite(ctx context.Context, profileID, mediaItemID string) (*userstore.Favorite, error) {
	var f userstore.Favorite
	var addedAt time.Time
	err := s.pool.QueryRow(ctx,
		`SELECT profile_id, media_item_id, added_at FROM user_favorites
		 WHERE user_id = $1 AND profile_id = $2 AND media_item_id = $3`,
		s.userID, profileID, mediaItemID,
	).Scan(&f.ProfileID, &f.MediaItemID, &addedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("getting favorite: %w", err)
	}
	f.AddedAt = timeToString(addedAt)
	return &f, nil
}

func (s *PostgresUserStore) GetWatchlistEntry(ctx context.Context, profileID, mediaItemID string) (*userstore.WatchlistEntry, error) {
	var e userstore.WatchlistEntry
	var addedAt time.Time
	err := s.db.QueryRow(ctx,
		`SELECT profile_id, media_item_id, added_at, COALESCE(promotion_source, xmin::text) FROM user_watchlist
		 WHERE user_id = $1 AND profile_id = $2 AND media_item_id = $3`,
		s.userID, profileID, mediaItemID,
	).Scan(&e.ProfileID, &e.MediaItemID, &addedAt, &e.Version)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("getting watchlist entry: %w", err)
	}
	e.AddedAt = timeToString(addedAt)
	return &e, nil
}

func (s *PostgresUserStore) ListFavoritesByMediaItems(ctx context.Context, profileID string, mediaItemIDs []string) (map[string]bool, error) {
	result := make(map[string]bool, len(mediaItemIDs))
	if len(mediaItemIDs) == 0 {
		return result, nil
	}

	// One statement shape for every batch size, as ListProgressByMediaItems.
	rows, err := s.pool.Query(ctx,
		`SELECT media_item_id FROM user_favorites
		 WHERE user_id = $1 AND profile_id = $2 AND media_item_id = ANY($3::text[])`,
		s.userID, profileID, mediaItemIDs,
	)
	if err != nil {
		return nil, fmt.Errorf("listing favorites by media items: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var mediaItemID string
		if err := rows.Scan(&mediaItemID); err != nil {
			return nil, fmt.Errorf("scanning favorite row: %w", err)
		}
		result[mediaItemID] = true
	}
	return result, rows.Err()
}

// --- Watchlist ---

func (s *PostgresUserStore) AddToWatchlist(ctx context.Context, profileID, mediaItemID string) (bool, error) {
	return s.AddToWatchlistAt(ctx, profileID, mediaItemID, time.Now().UTC())
}

func (s *PostgresUserStore) AddToWatchlistAt(ctx context.Context, profileID, mediaItemID string, addedAt time.Time) (bool, error) {
	return s.AddPromotedWatchlistEntry(ctx, profileID, mediaItemID, addedAt, "")
}

func (s *PostgresUserStore) AddPromotedWatchlistEntry(ctx context.Context, profileID, mediaItemID string, addedAt time.Time, source string) (bool, error) {
	return s.addWatchlistEntry(ctx, profileID, mediaItemID, addedAt, source, false)
}

func (s *PostgresUserStore) AddSyncedWatchlistEntry(ctx context.Context, profileID, mediaItemID string, addedAt time.Time) (bool, error) {
	return s.addWatchlistEntry(ctx, profileID, mediaItemID, addedAt, "", true)
}

func (s *PostgresUserStore) addWatchlistEntry(ctx context.Context, profileID, mediaItemID string, addedAt time.Time, source string, imported bool) (bool, error) {
	at := addedAt.UTC()
	var added bool
	err := s.db.QueryRow(ctx, `
		WITH inserted AS (
			INSERT INTO user_watchlist (user_id, profile_id, media_item_id, added_at, promotion_source)
			VALUES ($1, $2, $3, $4, NULLIF($5, ''))
			ON CONFLICT DO NOTHING
			RETURNING media_item_id
		),
		synced AS (
			UPDATE watch_provider_list_items w
			SET local_present = true,
				last_seen_local_at = GREATEST(COALESCE(w.last_seen_local_at, $4), $4),
				last_error = '',
				updated_at = now()
			FROM watch_provider_connections c, inserted i
			WHERE NOT $6::boolean
			  AND w.connection_id = c.id
			  AND c.user_id = $1
			  AND c.profile_id = $2
			  AND w.list_kind = 'watchlist'
			  AND w.media_item_id = i.media_item_id
		)
		SELECT EXISTS(SELECT 1 FROM inserted)`,
		s.userID, profileID, mediaItemID, at, source, imported,
	).Scan(&added)
	if err != nil {
		return false, err
	}
	return added, nil
}

func (s *PostgresUserStore) ListFavoritesByMediaItemsForSync(ctx context.Context, profileID, connectionID string, mediaItemIDs []string) (map[string]bool, error) {
	return s.listItemsPresentForSync(ctx, `SELECT l.media_item_id FROM user_favorites l `+syncListPresenceFilter,
		"favorites", profileID, connectionID, mediaItemIDs)
}

func (s *PostgresUserStore) ListWatchlistByMediaItemsForSync(ctx context.Context, profileID, connectionID string, mediaItemIDs []string) (map[string]bool, error) {
	return s.listItemsPresentForSync(ctx, `SELECT l.media_item_id FROM user_watchlist l `+syncListPresenceFilter,
		"watchlist", profileID, connectionID, mediaItemIDs)
}

// Read membership and removal intent in one snapshot. A user re-add puts the
// item back on this connection's shadow too, while another provider's import
// can restore profile membership without canceling this connection's removal.
const syncListPresenceFilter = `
	WHERE l.user_id = $1 AND l.profile_id = $2 AND l.media_item_id = ANY($3)
	  AND NOT EXISTS (
		SELECT 1
		FROM watch_provider_list_items w
		JOIN watch_provider_connections c ON c.id = w.connection_id
		WHERE c.id = $4::uuid AND c.user_id = l.user_id AND c.profile_id = l.profile_id
		  AND w.list_kind = $5 AND w.media_item_id = l.media_item_id
		  AND NOT w.local_present AND w.last_removed_local_at IS NOT NULL
	  )`

func (s *PostgresUserStore) listItemsPresentForSync(ctx context.Context, query, kind, profileID, connectionID string, mediaItemIDs []string) (map[string]bool, error) {
	present := make(map[string]bool)
	if len(mediaItemIDs) == 0 {
		return present, nil
	}
	rows, err := s.pool.Query(ctx, query, s.userID, profileID, mediaItemIDs, connectionID, kind)
	if err != nil {
		return nil, fmt.Errorf("read personal list membership for watch sync: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		present[id] = true
	}
	return present, rows.Err()
}

func (s *PostgresUserStore) RemoveObservedWatchlistEntry(ctx context.Context, profileID, mediaItemID, version string) (bool, error) {
	var removed bool
	err := s.pool.QueryRow(ctx, `
		WITH deleted AS (
			DELETE FROM user_watchlist
			WHERE user_id = $1 AND profile_id = $2 AND media_item_id = $3
			  AND COALESCE(promotion_source, xmin::text) = $4
			RETURNING media_item_id
		),
		synced AS (
			UPDATE watch_provider_list_items w
			SET local_present = false,
				last_removed_local_at = GREATEST(now(), w.last_exported_at),
				last_error = '',
				updated_at = now()
			FROM watch_provider_connections c, deleted d
			WHERE w.connection_id = c.id
			  AND c.user_id = $1
			  AND c.profile_id = $2
			  AND w.list_kind = 'watchlist'
			  AND w.media_item_id = d.media_item_id
		)
		SELECT EXISTS(SELECT 1 FROM deleted)`,
		s.userID, profileID, mediaItemID, version,
	).Scan(&removed)
	return removed, err
}

func (s *PostgresUserStore) RemoveFromWatchlist(ctx context.Context, profileID, mediaItemID string) (bool, error) {
	return s.removeFromWatchlist(ctx, profileID, mediaItemID, nil)
}

func (s *PostgresUserStore) RemoveSyncedWatchlistEntry(ctx context.Context, profileID, mediaItemID, connectionID string) (bool, error) {
	return s.removeFromWatchlist(ctx, profileID, mediaItemID, &connectionID)
}

// removeFromWatchlist handles provider acknowledgments in the same write as
// the local deletion, as removeFavorite does.
func (s *PostgresUserStore) removeFromWatchlist(ctx context.Context, profileID, mediaItemID string, connectionID *string) (bool, error) {
	var removed bool
	err := s.pool.QueryRow(ctx, `
		WITH deleted AS (
			DELETE FROM user_watchlist
			WHERE user_id = $1 AND profile_id = $2 AND media_item_id = $3
			RETURNING media_item_id
		),
		synced AS (
			UPDATE watch_provider_list_items w
			SET local_present = false,
				remote_present = $4::uuid IS NULL AND w.remote_present,
				last_removed_remote_at = CASE WHEN $4::uuid IS NOT NULL THEN now() ELSE w.last_removed_remote_at END,
				last_removed_local_at = CASE WHEN $4::uuid IS NULL THEN GREATEST(now(), w.last_exported_at) END,
				last_error = '',
				updated_at = now()
			FROM watch_provider_connections c, deleted d
			WHERE w.connection_id = c.id
			  AND c.user_id = $1
			  AND c.profile_id = $2
			  AND ($4::uuid IS NULL OR c.id = $4::uuid)
			  AND w.list_kind = 'watchlist'
			  AND w.media_item_id = d.media_item_id
		)
		SELECT EXISTS(SELECT 1 FROM deleted)`,
		s.userID, profileID, mediaItemID, connectionID,
	).Scan(&removed)
	if err != nil {
		return false, err
	}
	return removed, nil
}

func (s *PostgresUserStore) ListWatchlist(ctx context.Context, profileID string, limit, offset int) ([]userstore.WatchlistEntry, error) {
	// Items with a synced sort_index (mirrored from a provider) come first in
	// that order; locally-added items (sort_index NULL) fall back to newest-first.
	rows, err := s.pool.Query(ctx,
		`SELECT profile_id, media_item_id, added_at FROM user_watchlist
		 WHERE user_id = $1 AND profile_id = $2
		 ORDER BY sort_index ASC NULLS LAST, added_at DESC LIMIT $3 OFFSET $4`,
		s.userID, profileID, limit, offset,
	)
	if err != nil {
		return nil, fmt.Errorf("listing watchlist: %w", err)
	}
	defer rows.Close()

	var entries []userstore.WatchlistEntry
	for rows.Next() {
		var w userstore.WatchlistEntry
		var addedAt time.Time
		if err := rows.Scan(&w.ProfileID, &w.MediaItemID, &addedAt); err != nil {
			return nil, fmt.Errorf("scanning watchlist row: %w", err)
		}
		w.AddedAt = timeToString(addedAt)
		entries = append(entries, w)
	}
	return entries, rows.Err()
}

// ListWatchlistPage pages by keyset over (added_at DESC, media_item_id DESC);
// see ListFavoritesPage for the precision rule.
func (s *PostgresUserStore) ListWatchlistPage(ctx context.Context, profileID string, after *userstore.ListKey, limit int) ([]userstore.WatchlistEntry, error) {
	query, args, err := s.listKeysetQuery(`SELECT profile_id, media_item_id, added_at FROM user_watchlist`, profileID, after, limit)
	if err != nil {
		return nil, err
	}
	rows, err := s.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("listing watchlist page: %w", err)
	}
	defer rows.Close()

	var entries []userstore.WatchlistEntry
	for rows.Next() {
		var w userstore.WatchlistEntry
		var addedAt time.Time
		if err := rows.Scan(&w.ProfileID, &w.MediaItemID, &addedAt); err != nil {
			return nil, fmt.Errorf("scanning watchlist row: %w", err)
		}
		w.AddedAt = addedAt.UTC().Format(time.RFC3339Nano)
		entries = append(entries, w)
	}
	return entries, rows.Err()
}

func (s *PostgresUserStore) InWatchlist(ctx context.Context, profileID, mediaItemID string) (bool, error) {
	var count int
	err := s.pool.QueryRow(ctx, inWatchlistSQL, s.userID, profileID, mediaItemID).Scan(&count)
	return count > 0, err
}

// ReplaceWatchlistOrder mirrors a provider's watchlist order: the given media
// item ids get sort_index 0..N-1 in order, and every other watchlist row for
// the profile is reset to NULL (falling back to added_at ordering). Pass an
// empty slice to clear all synced ordering.
func (s *PostgresUserStore) ReplaceWatchlistOrder(ctx context.Context, profileID string, orderedMediaItemIDs []string) error {
	if len(orderedMediaItemIDs) == 0 {
		// Clear all synced ordering — revert to added_at ordering.
		if _, err := s.pool.Exec(ctx,
			`UPDATE user_watchlist SET sort_index = NULL
			 WHERE user_id = $1 AND profile_id = $2 AND sort_index IS NOT NULL`,
			s.userID, profileID,
		); err != nil {
			return fmt.Errorf("clear watchlist order: %w", err)
		}
		return nil
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin watchlist order tx: %w", err)
	}
	defer tx.Rollback(ctx)

	if _, err := tx.Exec(ctx,
		`UPDATE user_watchlist SET sort_index = NULL
		 WHERE user_id = $1 AND profile_id = $2 AND sort_index IS NOT NULL
		   AND NOT (media_item_id = ANY($3))`,
		s.userID, profileID, orderedMediaItemIDs,
	); err != nil {
		return fmt.Errorf("clear stale watchlist order: %w", err)
	}

	if _, err := tx.Exec(ctx,
		`UPDATE user_watchlist w
		 SET sort_index = v.idx
		 FROM (
		   SELECT unnest($3::text[]) AS media_item_id,
		          generate_subscripts($3::text[], 1) - 1 AS idx
		 ) v
		 WHERE w.user_id = $1 AND w.profile_id = $2 AND w.media_item_id = v.media_item_id`,
		s.userID, profileID, orderedMediaItemIDs,
	); err != nil {
		return fmt.Errorf("apply watchlist order: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit watchlist order: %w", err)
	}
	return nil
}

func (s *PostgresUserStore) RemoveWatchedFromWatchlist(ctx context.Context, profileID string) (bool, error) {
	var enabled bool
	err := s.pool.QueryRow(ctx,
		`SELECT remove_watched_from_watchlist FROM user_profiles WHERE user_id = $1 AND id = $2`,
		s.userID, profileID,
	).Scan(&enabled)
	if errors.Is(err, pgx.ErrNoRows) {
		// Default-on when the profile row is unexpectedly absent.
		return true, nil
	}
	if err != nil {
		return true, fmt.Errorf("get remove_watched_from_watchlist: %w", err)
	}
	return enabled, nil
}

func (s *PostgresUserStore) ListWatchlistByMediaItems(ctx context.Context, profileID string, mediaItemIDs []string) (map[string]bool, error) {
	result := make(map[string]bool, len(mediaItemIDs))
	if len(mediaItemIDs) == 0 {
		return result, nil
	}

	// One statement shape for every batch size, as ListProgressByMediaItems.
	rows, err := s.pool.Query(ctx,
		`SELECT media_item_id FROM user_watchlist
		 WHERE user_id = $1 AND profile_id = $2 AND media_item_id = ANY($3::text[])`,
		s.userID, profileID, mediaItemIDs,
	)
	if err != nil {
		return nil, fmt.Errorf("listing watchlist by media items: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var mediaItemID string
		if err := rows.Scan(&mediaItemID); err != nil {
			return nil, fmt.Errorf("scanning watchlist row: %w", err)
		}
		result[mediaItemID] = true
	}
	return result, rows.Err()
}
