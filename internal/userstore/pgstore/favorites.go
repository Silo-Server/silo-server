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
	tag, err := s.pool.Exec(ctx,
		`INSERT INTO user_favorites (user_id, profile_id, media_item_id, added_at)
		 VALUES ($1, $2, $3, $4)
		 ON CONFLICT DO NOTHING`,
		s.userID, profileID, mediaItemID, addedAt.UTC(),
	)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}

func (s *PostgresUserStore) RemoveFavorite(ctx context.Context, profileID, mediaItemID string) (bool, error) {
	tag, err := s.pool.Exec(ctx,
		`DELETE FROM user_favorites WHERE user_id = $1 AND profile_id = $2 AND media_item_id = $3`,
		s.userID, profileID, mediaItemID,
	)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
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
	err := s.pool.QueryRow(ctx,
		`SELECT profile_id, media_item_id, added_at, xmin::text::bigint FROM user_watchlist
		 WHERE user_id = $1 AND profile_id = $2 AND media_item_id = $3`,
		s.userID, profileID, mediaItemID,
	).Scan(&e.ProfileID, &e.MediaItemID, &addedAt, &e.Generation)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("getting watchlist entry: %w", err)
	}
	e.AddedAt = timeToString(addedAt)
	e.AddedAtMicros = addedAt.UnixMicro()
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
	tag, err := s.pool.Exec(ctx,
		`INSERT INTO user_watchlist (user_id, profile_id, media_item_id, added_at)
		 VALUES ($1, $2, $3, $4)
		 ON CONFLICT DO NOTHING`,
		s.userID, profileID, mediaItemID, addedAt.UTC(),
	)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}

func (s *PostgresUserStore) RemoveFromWatchlist(ctx context.Context, profileID, mediaItemID string) (bool, error) {
	tag, err := s.pool.Exec(ctx,
		`DELETE FROM user_watchlist WHERE user_id = $1 AND profile_id = $2 AND media_item_id = $3`,
		s.userID, profileID, mediaItemID,
	)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}

func (s *PostgresUserStore) RemoveWatchlistEntry(ctx context.Context, entry userstore.WatchlistEntry) (bool, error) {
	tag, err := s.pool.Exec(ctx,
		`DELETE FROM user_watchlist WHERE user_id = $1 AND profile_id = $2 AND media_item_id = $3 AND xmin::text::bigint = $4`,
		s.userID, entry.ProfileID, entry.MediaItemID, entry.Generation)
	if err != nil || tag.RowsAffected() > 0 {
		return tag.RowsAffected() > 0, err
	}
	// A sort_index update changes xmin too. A new added_at proves a
	// replacement, but an identical timestamp can mean either a reorder
	// or a fresh import. Never retry a delete against the newer row here.
	current, err := s.GetWatchlistEntry(ctx, entry.ProfileID, entry.MediaItemID)
	if err != nil || current == nil || current.AddedAtMicros != entry.AddedAtMicros {
		return false, err
	}
	return false, userstore.ErrWatchlistChanged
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
