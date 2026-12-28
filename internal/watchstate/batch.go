package watchstate

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

// ApplyManualWatchedBatch marks watchedTargets watched and resolves clears
// inside one atomic store transaction, and runs also with it. Both leaf sets must be
// disjoint.
func (s *Service) ApplyManualWatchedBatch(
	ctx context.Context,
	userID int,
	profileID string,
	watchedTargets []LeafWatchTarget,
	resolve userstore.ResolveUnwatched,
	at time.Time,
	also userstore.AlsoWrite,
) (ManualMarkResult, error) {
	if len(watchedTargets) == 0 && resolve == nil && also == nil {
		return ManualMarkResult{}, nil
	}
	store, err := s.storeForUser(ctx, userID)
	if err != nil {
		return ManualMarkResult{}, err
	}
	if at.IsZero() {
		at = time.Now().UTC()
	}

	// Completion can change before the mixed write obtains its profile lock.
	// Both stores skip completed targets inside the same transaction as clears.
	batchTargets, entries := s.buildManualWatchedBatch(ctx, profileID, watchedTargets, at)

	applier, ok := store.(userstore.WatchedBatchApplier)
	if !ok {
		return ManualMarkResult{}, errors.New("atomic mixed watched batch is unavailable")
	}
	applied, err := applier.ApplyWatchedBatch(ctx, profileID, batchTargets, entries, resolve, at, also)
	written := applied.Entries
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
