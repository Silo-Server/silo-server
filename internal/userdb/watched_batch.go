package userdb

import (
	"context"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

var _ userstore.WatchedBatchApplier = (*SQLiteUserStore)(nil)

type watchedBatchReader struct {
	db preferenceSettingsExecutor
}

// ApplyWatchedBatch applies watched marks and unwatched clears for one profile
// inside a single SQLite write transaction.
func (s *SQLiteUserStore) ApplyWatchedBatch(
	ctx context.Context,
	profileID string,
	watchedTargets []userstore.MarkWatchedTarget,
	watchedEntries []userstore.WatchHistoryEntry,
	resolve userstore.ResolveUnwatched,
	clearedAt time.Time,
	also userstore.AlsoWrite,
) (userstore.WatchedBatchResult, error) {
	hasWatched := false
	for _, target := range watchedTargets {
		if strings.TrimSpace(target.MediaItemID) != "" {
			hasWatched = true
			break
		}
	}
	var result userstore.WatchedBatchResult
	err := s.withPlaybackWrite(ctx, func(tx preferenceSettingsExecutor, at time.Time) error {
		if resolve != nil {
			ids, err := resolve(watchedBatchReader{db: tx})
			if err != nil {
				return err
			}
			result.ClearedIDs = compactText(ids)
		}
		if hasWatched {
			var err error
			result.Entries, err = markWatchedBatchTx(ctx, tx, profileID, watchedTargets, watchedEntries, at, playbackOrder{})
			if err != nil {
				return err
			}
		}
		if len(result.ClearedIDs) > 0 {
			clearTime := clearedAt
			if clearTime.IsZero() {
				clearTime = at
			}
			if err := clearWatchedState(ctx, tx, profileID, result.ClearedIDs, clearTime); err != nil {
				return err
			}
		}
		if also != nil {
			return also(ctx, nil)
		}
		return nil
	})
	if err != nil {
		return userstore.WatchedBatchResult{}, err
	}
	return result, nil
}
