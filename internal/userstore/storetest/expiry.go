package storetest

import (
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

// RunExpiryOrder covers two plays whose samples were accepted while the
// progress store was unavailable. The newest sample wins in either sweep order.
func RunExpiryOrder(t *testing.T, store userstore.UserStore) {
	t.Helper()
	ctx := t.Context()
	if err := store.CreateProfile(ctx, userstore.Profile{ID: "p1", Name: "Viewer"}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	older := now.Add(-10 * time.Minute)
	newer := now.Add(-9 * time.Minute)
	for _, order := range [][]time.Time{{older, newer}, {newer, older}} {
		item := uuid.NewString()
		for _, acceptedAt := range order {
			position := 900.0
			if acceptedAt.Equal(newer) {
				position = 300
			}
			_, _, err := userstore.CommitPlaybackStop(ctx, store, userstore.PlaybackStopWrite{
				Entry: userstore.WatchHistoryEntry{ID: uuid.NewString(), ProfileID: "p1", MediaItemID: item,
					WatchedAt: now.Format(time.RFC3339), DurationSeconds: 3600, Source: userstore.WatchHistorySourcePlayback},
				ReplayUntil:              now.Add(time.Hour),
				PositionSeconds:          position,
				KeepProgressWrittenSince: acceptedAt,
			})
			if err != nil {
				t.Fatal(err)
			}
		}
		progress, err := store.GetProgress(ctx, "p1", item)
		if err != nil || progress == nil || progress.PositionSeconds != 300 {
			t.Errorf("expiry order %v: got %+v, %v, want the later seek to 300 seconds", order, progress, err)
		}
	}
}
