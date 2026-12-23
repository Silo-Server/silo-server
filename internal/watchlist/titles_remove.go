package watchlist

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	"github.com/jackc/pgx/v5"
)

// Read the viewer's entry and shared title in one snapshot. An import
// may preserve added_at on a replacement, so use the row's inserting
// transaction (xmin) to distinguish entries during this request.
func (r *titlesRepo) observe(ctx context.Context, v Viewer, mediaType string, tmdbID int) (*Observation, error) {
	var version string
	title, err := scanTitle(r.pool.QueryRow(ctx, `SELECT `+titleColumns+`,
		COALESCE((SELECT e.xmin::text FROM user_watchlist_titles e
		          WHERE e.title_id = t.id AND e.user_id = $3 AND e.profile_id = $4), '')`+
		titleByTMDBFrom, mediaType, strconv.Itoa(tmdbID), v.UserID, v.ProfileID), &version)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading watchlist title and entry: %w", err)
	}
	return &Observation{Title: title, EntryVersion: version}, nil
}

// removeByTMDB removes the profile's entry for the title holding the TMDB ID
// (current or former), deleting the title when no entry remains. It returns
// the title as it was, or nil when no title holds the ID.
func (r *titlesRepo) removeByTMDB(ctx context.Context, userID int, profileID, mediaType string, tmdbID int, observed *Observation) (*Title, bool, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, false, fmt.Errorf("beginning watchlist title remove: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	titleID, found, err := lockTitleByTMDB(ctx, tx, mediaType, tmdbID)
	if err != nil || !found {
		return nil, false, err
	}
	title, err := removalTitleLocked(ctx, tx, userID, profileID, titleID, observed)
	if err != nil || title == nil {
		return nil, false, err
	}
	if err := keepSyncTitleIDsLocked(ctx, tx, userID, profileID, titleID); err != nil {
		return nil, false, err
	}
	removed, err := deleteEntryLocked(ctx, tx, userID, profileID, titleID)
	if err != nil {
		return nil, false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, false, fmt.Errorf("committing watchlist title remove: %w", err)
	}
	return title, removed, nil
}

// Every writer takes the title lock first. A shared title can outlive
// the viewer's entry, so check its version under that lock.
func removalTitleLocked(ctx context.Context, tx pgx.Tx, userID int, profileID string, titleID int64, observed *Observation) (*Title, error) {
	if observed == nil {
		title, err := scanTitle(tx.QueryRow(ctx, `SELECT `+titleColumns+` FROM watchlist_titles t WHERE t.id = $1`, titleID))
		if err != nil {
			return nil, fmt.Errorf("reading watchlist title: %w", err)
		}
		return &title, nil
	}
	if titleID != observed.Title.ID {
		return nil, nil
	}
	var same bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (
        SELECT 1 FROM user_watchlist_titles
        WHERE user_id = $1 AND profile_id = $2 AND title_id = $3 AND xmin::text = $4
    )`, userID, profileID, titleID, observed.EntryVersion).Scan(&same); err != nil {
		return nil, fmt.Errorf("checking watchlist entry: %w", err)
	}
	if !same {
		return nil, nil
	}
	return &observed.Title, nil
}
