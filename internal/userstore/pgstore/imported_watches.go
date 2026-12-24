package pgstore

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

var _ userstore.ImportedWatchChecker = (*PostgresUserStore)(nil)

// maxImportedWatchCheck bounds the watches one statement compares. With
// out-of-date statistics Postgres may compare every watch with every row read for
// them, so the cost can grow with the square of this.
const maxImportedWatchCheck = 500

// CheckImportedWatches implements userstore.ImportedWatchChecker. Each
// condition is the one SetProgressIfNewer or AddHistoryIfMissing applies to a
// completed watch, so a settled write is one that would have changed nothing.
//
// The rows are read once for all the watches, not looked up per watch: before
// the tables' statistics include the profile, as in a first import, the planner
// serves each progress lookup from an index on the profile alone and reads all
// its rows.
// Of an item's plays in one second only the newest matters: if a removal hides
// that one, it hides the rest.
func (s *PostgresUserStore) CheckImportedWatches(ctx context.Context, profileID string, watches []userstore.ImportedWatch) ([]userstore.ImportedWatchState, error) {
	states := make([]userstore.ImportedWatchState, 0, len(watches))
	for chunk := range slices.Chunk(watches, maxImportedWatchCheck) {
		ids := make([]string, len(chunk))
		times, seconds := make([]time.Time, len(chunk)), make([]time.Time, len(chunk))
		for i, watch := range chunk {
			ids[i], times[i], seconds[i] = watch.MediaItemID, watch.WatchedAt.UTC(), watch.WatchedAt.UTC().Truncate(time.Second)
		}
		rows, err := s.pool.Query(ctx, `
			WITH progress AS MATERIALIZED (
				SELECT media_item_id, event_at FROM user_watch_progress
				WHERE user_id = $1 AND profile_id = $2 AND media_item_id = ANY($3::text[])
			), history AS MATERIALIZED (
				SELECT media_item_id, date_trunc('second', watched_at) AS second, MAX(watched_at) AS watched_at
				FROM user_watch_history
				WHERE user_id = $1 AND profile_id = $2 AND media_item_id = ANY($3::text[]) AND completed
				GROUP BY 1, 2
			), hidden AS MATERIALIZED (
				SELECT media_item_id, hidden_before FROM user_history_hidden_items
				WHERE user_id = $1 AND profile_id = $2 AND media_item_id = ANY($3::text[])
			)
			SELECT COALESCE(hhi.hidden_before >= w.watched_at, false) OR COALESCE(p.event_at >= w.watched_at, false),
				COALESCE(hhi.hidden_before >= w.watched_at, false)
					OR (h.watched_at IS NOT NULL AND (hhi.hidden_before IS NULL OR h.watched_at > hhi.hidden_before))
			FROM unnest($3::text[], $4::timestamptz[], $5::timestamptz[]) WITH ORDINALITY AS w(media_item_id, watched_at, second, position)
			LEFT JOIN hidden hhi ON hhi.media_item_id = w.media_item_id
			LEFT JOIN progress p ON p.media_item_id = w.media_item_id
			LEFT JOIN history h ON h.media_item_id = w.media_item_id AND h.second = w.second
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
