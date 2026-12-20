package userdb

import (
	"context"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

var _ userstore.WatchedBatchApplier = (*SQLiteUserStore)(nil)

// ApplyWatchedBatch applies watched marks and unwatched clears for one profile
// inside a single SQLite write transaction.
func (s *SQLiteUserStore) ApplyWatchedBatch(
	ctx context.Context,
	profileID string,
	watchedTargets []userstore.MarkWatchedTarget,
	watchedEntries []userstore.WatchHistoryEntry,
	unwatchedIDs []string,
	clearedAt time.Time,
) ([]userstore.WatchHistoryEntry, error) {
	hasWatched := false
	for _, target := range watchedTargets {
		if strings.TrimSpace(target.MediaItemID) != "" {
			hasWatched = true
			break
		}
	}
	cleanUnwatched := compactText(unwatchedIDs)
	if !hasWatched && len(cleanUnwatched) == 0 {
		return nil, nil
	}

	var written []userstore.WatchHistoryEntry
	err := s.withPlaybackWrite(ctx, func(tx preferenceSettingsExecutor, at time.Time) error {
		if hasWatched {
			var err error
			written, err = markWatchedBatchTx(ctx, tx, profileID, watchedTargets, watchedEntries, at, nil)
			if err != nil {
				return err
			}
		}
		if len(cleanUnwatched) > 0 {
			clearTime := clearedAt
			if clearTime.IsZero() {
				clearTime = at
			}
			if err := clearWatchedState(ctx, tx, profileID, cleanUnwatched, clearTime); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return written, nil
}
