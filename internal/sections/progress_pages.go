package sections

import (
	"context"
	"errors"
	"fmt"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

const (
	// unfilteredProgressBatch and unfilteredProgressMaxRead bound the progress
	// read from a store that cannot filter it by library.
	unfilteredProgressBatch   = 1000
	unfilteredProgressMaxRead = 10 * unfilteredProgressBatch
)

// inProgressPages lists a profile's in-progress entries, newest first, only
// those of titles in libraryIDs when it names any. The pages must be read in
// order, without gaps.
func (f *Fetcher) inProgressPages(ctx context.Context, store userstore.UserStore, profileID string, libraryIDs []int) func(limit, offset int) ([]userstore.WatchProgress, error) {
	all := func(limit, offset int) ([]userstore.WatchProgress, error) {
		entries, err := store.ListProgress(ctx, profileID, "in_progress", limit, offset)
		if err != nil {
			return nil, fmt.Errorf("listing progress: %w", err)
		}
		return entries, nil
	}
	if len(libraryIDs) == 0 {
		return all
	}
	filtered := libraryProgressPages(all, func(entries []userstore.WatchProgress) ([]userstore.WatchProgress, error) {
		return f.progressInLibraries(ctx, entries, libraryIDs)
	})
	return func(limit, offset int) ([]userstore.WatchProgress, error) {
		entries, err := store.ListInProgressInLibraries(ctx, profileID, libraryIDs, limit, offset)
		if errors.Is(err, userstore.ErrProgressLibrariesUnsupported) {
			return filtered(limit, offset)
		}
		if err != nil {
			return nil, fmt.Errorf("listing progress: %w", err)
		}
		return entries, nil
	}
}

// libraryProgressPages pages through the entries of all that keep returns, so
// left-out titles don't use up the caller's scan limit. It reads at most
// unfilteredProgressMaxRead entries over all pages.
func libraryProgressPages(all func(limit, offset int) ([]userstore.WatchProgress, error), keep func([]userstore.WatchProgress) ([]userstore.WatchProgress, error)) func(limit, offset int) ([]userstore.WatchProgress, error) {
	var kept []userstore.WatchProgress
	read, done := 0, false
	return func(limit, offset int) ([]userstore.WatchProgress, error) {
		for len(kept) < offset+limit && !done {
			batch, err := all(unfilteredProgressBatch, read)
			if err != nil {
				return nil, err
			}
			read += len(batch)
			done = len(batch) < unfilteredProgressBatch || read >= unfilteredProgressMaxRead
			if batch, err = keep(batch); err != nil {
				return nil, err
			}
			kept = append(kept, batch...)
		}
		return kept[min(offset, len(kept)):min(offset+limit, len(kept))], nil
	}
}

// progressInLibraries keeps the entries whose movie, audiobook or episode is
// itself in one of libraryIDs, as ListInProgressInLibraries does.
func (f *Fetcher) progressInLibraries(ctx context.Context, entries []userstore.WatchProgress, libraryIDs []int) ([]userstore.WatchProgress, error) {
	if len(entries) == 0 {
		return nil, nil
	}
	ids := make([]string, len(entries))
	for i, entry := range entries {
		ids[i] = entry.MediaItemID
	}
	rows, err := f.pool.Query(ctx, `
		SELECT content_id FROM media_item_libraries WHERE content_id = ANY($1::text[]) AND media_folder_id = ANY($2::int[])
		UNION
		SELECT episode_id FROM episode_libraries WHERE episode_id = ANY($1::text[]) AND media_folder_id = ANY($2::int[])`, ids, libraryIDs)
	if err != nil {
		return nil, fmt.Errorf("matching progress to libraries: %w", err)
	}
	defer rows.Close()
	inLibraries := make(map[string]bool, len(ids))
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("matching progress to libraries: %w", err)
		}
		inLibraries[id] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("matching progress to libraries: %w", err)
	}
	var kept []userstore.WatchProgress
	for _, entry := range entries {
		if inLibraries[entry.MediaItemID] {
			kept = append(kept, entry)
		}
	}
	return kept, nil
}
