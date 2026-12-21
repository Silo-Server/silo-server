package handlers

import (
	"context"
	"testing"

	"github.com/google/uuid"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/playback/remotehistory"
)

type remoteHistoryPlans struct {
	*playback.MemoryPlanStoreV3
	policy remotehistory.Policy
}

func (s remoteHistoryPlans) RemoteHistory(context.Context, int, string, string) (remotehistory.Policy, error) {
	return s.policy, nil
}

func TestRemoteHistoryEffects(t *testing.T) {
	root := uuid.NewString()
	for _, tc := range []struct {
		name               string
		writer, checkpoint bool
		position           float64
	}{
		{"follower", false, false, 450},
		{"source yielding", true, true, 900},
		{"last screen", true, false, 900},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPlaybackServiceFixture(t)
			store := newPlaybackTestStore(t)
			provider := &recordingPlaybackWatchScrobbler{}
			f.handler.WatchScrobbler = provider
			f.handler.StoreProvider = testUserStoreProvider{store: store}
			f.handler.fileResolver = testPlaybackFileResolver{file: &models.MediaFile{ID: 100, ContentID: "movie", Duration: 3600}}
			f.handler.PlanStoreV3 = remoteHistoryPlans{f.handler.PlanStoreV3.(*playback.MemoryPlanStoreV3), remotehistory.Policy{ViewingID: root, Writer: tc.writer, Checkpoint: tc.checkpoint}}
			if err := store.UpdateProgress(t.Context(), f.caller.ProfileID, "movie", 450, 3600, f.handler.playbackThresholds(f.ctx)); err != nil {
				t.Fatal(err)
			}
			if _, err := f.handler.ApplyProgressV2(f.ctx, f.caller, f.session.ID, PlaybackProgressCommand{Sequence: 1, Position: 800}); err != nil {
				t.Fatal(err)
			}
			if current, err := f.manager.GetSession(f.session.ID); err != nil || current.Position != 800 {
				t.Fatalf("live sample lost: %v %v", current, err)
			}
			command := PlaybackStopCommand{StopID: uuid.NewString(), Sequence: 2, Position: new(900.0)}
			stopped, err := f.handler.StopPlaybackV2(f.ctx, f.caller, f.session.ID, command)
			if err != nil {
				t.Fatal(err)
			}
			if (stopped.HistoryID != "") != (tc.writer && !tc.checkpoint) {
				t.Errorf("unexpected history %#v", stopped)
			}
			if tc.writer && !tc.checkpoint {
				if len(provider.stops) != 1 || provider.stops[0].PlaybackSessionID != root {
					t.Fatal("final provider stop did not use the original viewing")
				}
			} else if len(provider.stops)+len(provider.pauses) != 0 {
				t.Fatal("an intermediate stop ended playback for providers")
			}
			progress, err := store.GetProgress(t.Context(), f.caller.ProfileID, "movie")
			if err != nil || progress == nil || progress.PositionSeconds != tc.position {
				t.Fatalf("progress=%+v err=%v, want %.1f", progress, err, tc.position)
			}
		})
	}
}
