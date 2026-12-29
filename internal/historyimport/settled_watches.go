package historyimport

import (
	"context"
	"log/slog"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

// settledWatches marks, by index, the records whose completed play the store
// already holds or refuses, so writing them again would change nothing. One
// read covers the batch: importing a source again brings back its whole
// history, and each unchanged record otherwise costs several statements.
//
// Only a completed play with one date for its progress and its history is
// checked; the rest are written as before. So is everything when the check
// fails, since the writes decide for themselves.
//
// Another write can change a play between the check and its turn in the batch.
// The run then ends as if that write had landed just after the batch, and the
// next import that reads the play writes it. Holding the profile's history lock
// for the batch would close the gap but block the viewer's own progress writes.
func (a *runApplier) settledWatches(ctx context.Context, records []Record, matches []*Match) []bool {
	settled := make([]bool, len(records))
	var watches []userstore.ImportedWatch
	var indexes []int
	for i, record := range records {
		if matches[i] == nil || !record.Played || record.Watchlisted || record.NoWatchState || record.HiddenFromResume ||
			record.UpdatedAt.IsZero() || record.LastPlayedAt == nil || !record.LastPlayedAt.Equal(record.UpdatedAt) {
			continue
		}
		watches = append(watches, userstore.ImportedWatch{MediaItemID: matches[i].MediaItemID, WatchedAt: record.UpdatedAt})
		indexes = append(indexes, i)
	}
	if len(watches) == 0 {
		return settled
	}
	store, err := a.service.stores.ForUser(ctx, a.run.UserID)
	if err != nil {
		return settled
	}
	states, err := userstore.CheckImportedWatches(ctx, store, a.run.ProfileID, watches)
	if err != nil {
		slog.WarnContext(ctx, "history import: checking for stored plays failed; writing every record", "run_id", a.run.ID, "error", err)
		return settled
	}
	for i, state := range states {
		settled[indexes[i]] = state.ProgressSettled && state.HistorySettled
	}
	return settled
}
