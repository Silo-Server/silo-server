package pgstore

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

var _ userstore.ImportedWatchChecker = (*PostgresUserStore)(nil)

// maxImportedWatchCheck bounds the watches one statement compares.
const maxImportedWatchCheck = 5000

// CheckImportedWatches implements userstore.ImportedWatchChecker. Each
// condition is the one SetProgressIfNewer or AddHistoryIfMissing applies to a
// completed watch, so a settled write is one that would have changed nothing.
func (s *PostgresUserStore) CheckImportedWatches(ctx context.Context, profileID string, watches []userstore.ImportedWatch) ([]userstore.ImportedWatchState, error) {
	states := make([]userstore.ImportedWatchState, 0, len(watches))
	for chunk := range slices.Chunk(watches, maxImportedWatchCheck) {
		ids := make([]string, len(chunk))
		times, seconds := make([]time.Time, len(chunk)), make([]time.Time, len(chunk))
		for i, watch := range chunk {
			ids[i], times[i], seconds[i] = watch.MediaItemID, watch.WatchedAt.UTC(), watch.WatchedAt.UTC().Truncate(time.Second)
		}
		rows, err := s.pool.Query(ctx, `
			SELECT COALESCE(hhi.hidden_before >= w.watched_at, false) OR EXISTS (
					SELECT 1 FROM user_watch_progress p
					WHERE p.user_id = $1 AND p.profile_id = $2 AND p.media_item_id = w.media_item_id
					  AND p.event_at >= w.watched_at
				),
				COALESCE(hhi.hidden_before >= w.watched_at, false) OR EXISTS (
					SELECT 1 FROM user_watch_history h
					WHERE h.user_id = $1 AND h.profile_id = $2 AND h.media_item_id = w.media_item_id
					  AND h.watched_at >= w.second AND h.watched_at < w.second + interval '1 second'
					  AND h.completed
					  AND (hhi.hidden_before IS NULL OR h.watched_at > hhi.hidden_before)
				)
			FROM unnest($3::text[], $4::timestamptz[], $5::timestamptz[]) WITH ORDINALITY AS w(media_item_id, watched_at, second, position)
			LEFT JOIN user_history_hidden_items hhi
			  ON hhi.user_id = $1 AND hhi.profile_id = $2 AND hhi.media_item_id = w.media_item_id
			ORDER BY w.position`,
			profilePlanArgs(s.userID, profileID, ids, times, seconds)...)
		if err != nil {
			return nil, fmt.Errorf("checking imported watches: %w", err)
		}
		for rows.Next() {
			var state userstore.ImportedWatchState
			if err := rows.Scan(&state.ProgressSettled, &state.HistorySettled); err != nil {
				rows.Close()
				return nil, fmt.Errorf("scanning imported watch state: %w", err)
			}
			states = append(states, state)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("checking imported watches: %w", err)
		}
	}
	return states, nil
}
