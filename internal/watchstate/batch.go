package watchstate

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

// ErrWatchedExpansionLimitExceeded reports that expanding parent targets
// exceeded the caller's leaf limit.
var ErrWatchedExpansionLimitExceeded = errors.New("watched expansion limit exceeded")

// ApplyManualWatchedBatch marks watchedTargets watched and clears unwatchedIDs
// inside one atomic store transaction. Both leaf sets must be disjoint.
func (s *Service) ApplyManualWatchedBatch(
	ctx context.Context,
	userID int,
	profileID string,
	watchedTargets []LeafWatchTarget,
	unwatchedIDs []string,
	at time.Time,
) (ManualMarkResult, error) {
	if len(watchedTargets) == 0 && len(unwatchedIDs) == 0 {
		return ManualMarkResult{}, nil
	}
	store, err := s.storeForUser(ctx, userID)
	if err != nil {
		return ManualMarkResult{}, err
	}
	if at.IsZero() {
		at = time.Now().UTC()
	}

	remainingWatched, err := s.dropCompletedTargets(ctx, store, profileID, watchedTargets)
	if err != nil {
		return ManualMarkResult{}, err
	}
	unwatchedIDs = compactItemIDs(unwatchedIDs)
	if len(remainingWatched) == 0 && len(unwatchedIDs) == 0 {
		return ManualMarkResult{}, nil
	}

	batchTargets, entries := s.buildManualWatchedBatch(ctx, profileID, remainingWatched, at)

	applier, ok := store.(userstore.WatchedBatchApplier)
	if !ok {
		return ManualMarkResult{}, errors.New("atomic mixed watched batch is unavailable")
	}
	written, err := applier.ApplyWatchedBatch(ctx, profileID, batchTargets, entries, unwatchedIDs, at)
	result := ManualMarkResult{Entries: written}
	if err != nil {
		return result, err
	}
	if len(written) > 0 {
		completedIDs := make([]string, 0, len(written))
		for _, entry := range written {
			completedIDs = append(completedIDs, entry.MediaItemID)
		}
		s.notifyWatchedCompleted(ctx, userID, profileID, completedIDs)
	}
	return result, nil
}

func (s *Service) buildManualWatchedBatch(
	ctx context.Context,
	profileID string,
	targets []LeafWatchTarget,
	watchedAt time.Time,
) ([]userstore.MarkWatchedTarget, []userstore.WatchHistoryEntry) {
	if len(targets) == 0 {
		return nil, nil
	}
	ids := make([]string, 0, len(targets))
	for _, target := range targets {
		ids = append(ids, target.MediaItemID)
	}
	identities := s.resolveStableIdentities(ctx, ids)

	batchTargets := make([]userstore.MarkWatchedTarget, 0, len(targets))
	entries := make([]userstore.WatchHistoryEntry, 0, len(targets))
	formattedAt := formatWatchedAt(watchedAt)
	for _, target := range targets {
		batchTargets = append(batchTargets, userstore.MarkWatchedTarget{
			MediaItemID:     target.MediaItemID,
			DurationSeconds: target.DurationSeconds,
			RecordRewatch:   target.RecordRewatch,
		})
		entries = append(entries, userstore.WatchHistoryEntry{
			ID:              uuid.NewString(),
			ProfileID:       profileID,
			MediaItemID:     target.MediaItemID,
			WatchedAt:       formattedAt,
			DurationSeconds: target.DurationSeconds,
			Completed:       true,
			Source:          userstore.WatchHistorySourceManual,
			Identity:        identities[target.MediaItemID],
		})
	}
	return batchTargets, entries
}

// WatchedItemIDsLimited returns the subset of ids that the profile has visible
// history or resume progress for, stopping early with
// ErrWatchedExpansionLimitExceeded as soon as more than limit matches exist.
func (s *Service) WatchedItemIDsLimited(
	ctx context.Context,
	userID int,
	profileID string,
	ids []string,
	limit int,
) ([]string, error) {
	ids = compactItemIDs(ids)
	if len(ids) == 0 {
		return nil, nil
	}
	store, err := s.storeForUser(ctx, userID)
	if err != nil {
		return nil, err
	}
	var watched []string
	for start := 0; start < len(ids); start += watchedItemIDBatch {
		batch := ids[start:min(start+watchedItemIDBatch, len(ids))]
		groups := make(map[string][]string, len(batch))
		for _, id := range batch {
			groups[id] = []string{id}
		}
		withHistory, err := store.LatestHistoryIDs(ctx, profileID, groups)
		if err != nil {
			return nil, err
		}
		withProgress, err := store.ListProgressByMediaItems(ctx, profileID, batch)
		if err != nil {
			return nil, err
		}
		for _, id := range batch {
			_, history := withHistory[id]
			_, progress := withProgress[id]
			if history || progress {
				watched = append(watched, id)
				if limit >= 0 && len(watched) > limit {
					return nil, ErrWatchedExpansionLimitExceeded
				}
			}
		}
	}
	return watched, nil
}
