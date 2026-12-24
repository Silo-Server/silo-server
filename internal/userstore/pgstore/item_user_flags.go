package pgstore

import (
	"context"
	"fmt"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

var _ userstore.ItemUserFlagStore = (*PostgresUserStore)(nil)

// itemUserFlagsSQL returns one row per flag that is set. The list branches are
// the ListFavoritesByMediaItems, ListWatchlistByMediaItems and
// ListNotInterestedByMediaItems reads. The played branch applies the
// visibility rules of ListProgressByMediaItems and ListCompletedHistoryItems
// one ID at a time. An edition of a book has the book's list memberships and
// its own played state. OFFSET 0 keeps each EXISTS a per-ID index probe:
// without it the planner may hash every completed row the profile has, which for a
// long watch history costs far more than the page's probes, and the probe
// keeps one plan for every profile, so a cached generic plan is safe. The
// progress probe says completed IS TRUE (the column is NOT NULL, so the rows
// match) because completed alone matches the partial index
// idx_uwp_profile_completed_cursor, which cannot seek the item; a generic plan
// that chose it read the profile's completed history for each played ID.
var itemUserFlagsSQL = `WITH books AS MATERIALIZED (` + booksOfSQL("$5") + `)
SELECT 'favorite', media_item_id, '' FROM user_favorites WHERE ` + listedSQL("$3") + `
UNION ALL
SELECT 'watchlist', media_item_id, '' FROM user_watchlist WHERE ` + listedSQL("$3") + `
UNION ALL
SELECT 'not_interested', media_item_id, '' FROM user_not_interested WHERE ` + listedSQL("$3") + `
UNION ALL
SELECT 'book', id, state_id FROM books
UNION ALL
SELECT 'played', t.media_item_id, '' FROM unnest($4::text[]) AS t(media_item_id)
	WHERE EXISTS (
		SELECT 1 FROM user_watch_progress wp
		WHERE wp.user_id = $1 AND wp.profile_id = $2 AND wp.media_item_id = t.media_item_id
		  AND wp.completed IS TRUE AND ` + visibleProgressSQL("wp") + `
		OFFSET 0
	) OR EXISTS (
		SELECT 1 FROM user_watch_history h
		WHERE h.user_id = $1 AND h.profile_id = $2 AND h.media_item_id = t.media_item_id
		  AND h.completed` + completedHistoryVisibleSQL + `
		OFFSET 0
	)`

func (s *PostgresUserStore) ItemUserFlags(ctx context.Context, profileID string, mediaItemIDs, playedIDs, editionIDs []string) (map[string]userstore.ItemUserFlags, bool, error) {
	result := make(map[string]userstore.ItemUserFlags)
	if len(mediaItemIDs) == 0 && len(playedIDs) == 0 {
		return result, true, nil
	}
	if mediaItemIDs == nil {
		mediaItemIDs = []string{}
	}
	if playedIDs == nil {
		playedIDs = []string{}
	}
	if editionIDs == nil {
		editionIDs = []string{}
	}
	rows, err := s.pool.Query(ctx, itemUserFlagsSQL, s.userID, profileID, mediaItemIDs, playedIDs, editionIDs)
	if err != nil {
		return nil, true, fmt.Errorf("listing item user flags: %w", err)
	}
	defer rows.Close()
	books := userstore.BookState{}
	for rows.Next() {
		var flag, mediaItemID, bookID string
		if err := rows.Scan(&flag, &mediaItemID, &bookID); err != nil {
			return nil, true, fmt.Errorf("scanning item user flag: %w", err)
		}
		if flag == "book" {
			books[mediaItemID] = bookID
			continue
		}
		flags := result[mediaItemID]
		switch flag {
		case "favorite":
			flags.Favorite = true
		case "watchlist":
			flags.InWatchlist = true
		case "not_interested":
			flags.NotInterested = true
		case "played":
			flags.Played = true
		}
		result[mediaItemID] = flags
	}
	if err := rows.Err(); err != nil {
		return nil, true, fmt.Errorf("iterating item user flags: %w", err)
	}
	for edition, book := range books {
		flags := result[book]
		flags.Played = result[edition].Played
		result[edition] = flags
	}
	return result, true, nil
}
