package handlers

import (
	"context"
	"errors"
	"testing"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/nodeauth/nodeauthtest"
	"github.com/Silo-Server/silo-server/internal/playback"
)

// A browser plays a progressive remux from its first keyframe and can't skip
// to the target. Regression (#3663): with keyframes 9.7 s apart, a 5 s skip
// started at the keyframe playback had already passed, so it went back.
func TestForwardSeekOnAProgressiveRemuxMovesPlaybackForward(t *testing.T) {
	keyframes := []float64{1504.75, 1514.43, 1524.106, 1533.8}
	for _, tc := range []struct {
		name                   string
		delivery               playback.DeliveryV3
		from                   *float64
		target                 float64
		probeErr               error
		wantOrigin, wantPlayer float64
	}{
		{"no keyframe between the position and the target", playback.DeliveryRemuxProgressiveV3, new(1515.757), 1520.757, nil, 1524.106, 0},
		{"the target's keyframe is already ahead", playback.DeliveryRemuxProgressiveV3, new(1515.757), 1525.757, nil, 1524.106, 1.651},
		{"a seek back", playback.DeliveryRemuxProgressiveV3, new(1525.0), 1520.0, nil, 1514.43, 5.57},
		{"a client that can skip the lead-in sends no position", playback.DeliveryRemuxProgressiveV3, nil, 1520.757, nil, 1514.43, 6.327},
		{"HLS skips the lead-in itself", playback.DeliveryRemuxHLSV3, new(1515.757), 1520.757, nil, 1514.43, 6.327},
		{"no later keyframe", playback.DeliveryRemuxProgressiveV3, new(1534.0), 1539.0, nil, 1533.8, 5.2},
		{"a failed look ahead keeps the target's keyframe", playback.DeliveryRemuxProgressiveV3, new(1515.757), 1520.757, errors.New("probe failed"), 1514.43, 6.327},
	} {
		t.Run(tc.name, func(t *testing.T) {
			handler := &PlaybackHandler{}
			var sought []float64
			handler.copySeekAnchor = func(_ context.Context, _, _ string, requested float64, segment int) (float64, int, error) {
				sought = append(sought, requested)
				if tc.probeErr != nil && len(sought) > 1 {
					return 0, 0, tc.probeErr
				}
				anchor := 0.0
				for _, k := range keyframes {
					if k <= requested {
						anchor = k
					}
				}
				return anchor, computeStartSegment(anchor, segment), nil
			}
			result := playback.PlannerResultV3{
				Plan:            &playback.PlanV3{Delivery: tc.delivery, Timeline: playback.TimelineV3{SourceStartSeconds: tc.target}},
				SeekFromSeconds: tc.from,
			}
			timeline, transportErr := handler.prepareTransportTimelineV3(t.Context(), &playback.Session{ID: "session-1"}, v3HandlerFixtureFile(t), result)
			if transportErr != nil {
				t.Fatal(transportErr)
			}
			plan := result.Plan.Timeline
			near := func(got, want float64) bool { return got-want < 0.001 && want-got < 0.001 }
			if !near(timeline.streamOriginSeconds, tc.wantOrigin) || !near(plan.StreamOriginSeconds, tc.wantOrigin) || !near(plan.PlayerStartSeconds, tc.wantPlayer) {
				t.Fatalf("origin = %v (plan %v), player start %v; want %v and %v", timeline.streamOriginSeconds, plan.StreamOriginSeconds, plan.PlayerStartSeconds, tc.wantOrigin, tc.wantPlayer)
			}
			// FFmpeg is given a position whose keyframe is the origin.
			if want := sought[len(sought)-1]; tc.wantPlayer == 0 && timeline.seekSeconds != want {
				t.Fatalf("seek = %v, want the resolved position %v", timeline.seekSeconds, want)
			}
		})
	}
}

// The position a replan carries reaches the timeline, and the session resumes
// where the stream starts.
func TestReplanPlaybackV2ForwardSeekStartsAtALaterKeyframe(t *testing.T) {
	file := v3HandlerFixtureFile(t)
	file.AudioTracks = append(file.AudioTracks, models.AudioTrack{Codec: "aac", Channels: 2, Layout: "stereo", Language: "spa"})
	handler := newKeyedPlaybackHandler(playback.NewSessionManager(0, 0), testPlaybackFileResolver{file: file})
	handler.JWTSecret = "test-secret"
	handler.NodeKeys = nodeauthtest.SameKey("test-secret")
	handler.SettingsRepo = &mutablePlaybackSettingsV3{values: map[string]string{}}
	handler.ItemAccess = allowAllPlaybackItemAccess{}
	handler.copySeekAnchor = func(_ context.Context, _, _ string, requested float64, segment int) (float64, int, error) {
		anchor := float64(int(requested/10) * 10)
		return anchor, computeStartSegment(anchor, segment), nil
	}
	start := v3HandlerStartRequest()
	start.ClientPlaybackContext.Deliveries[playback.DeliveryClassProgressiveV3] = playback.DeliveryCapabilityV3{Enabled: true, SupportedOnDevice: true}
	audioIndex := 1
	start.AudioTrackID, start.AudioTrackIndex = playback.TrackIDV3(file.ID, "audio", audioIndex), &audioIndex
	started := startPlayableDecisionV2(t, handler, marshalV3StartRequest(t, start))
	if started.PlaybackPlan.Delivery != playback.DeliveryRemuxProgressiveV3 {
		t.Fatalf("delivery = %s, want a progressive remux", started.PlaybackPlan.Delivery)
	}

	replanned := replanPlaybackDecisionV2(t, handler, started.SessionID, playback.ReplanRequestV3{
		ProtocolVersion: playback.ProtocolV3, Operation: playback.ReplanOperationSeekReanchorV3,
		PlaybackAttemptID: start.PlaybackAttemptID, ReplanRequestID: "forward-seek-0001",
		FailedPlanID: started.PlaybackPlan.PlanID, PlanAttemptID: "plan-attempt-seek-0001",
		PlanAttemptKey: playback.PlanAttemptKeyV3(*started.PlaybackPlan, start.ClientPlaybackContext.Output.OutputContextID, nil),
		AttemptCount:   1, QualityPreference: start.QualityPreference,
		PositionSeconds: 116, SeekFromSeconds: new(111.0),
		SelectedTracks: started.PlaybackPlan.SelectedTracks,
		Capabilities:   start.Capabilities, ClientPlaybackContext: start.ClientPlaybackContext,
	})
	if replanned.PlaybackPlan == nil {
		t.Fatalf("replan returned no plan: %#v", replanned.Terminal)
	}
	if got := replanned.PlaybackPlan.Timeline; got.SourceStartSeconds != 120 || got.StreamOriginSeconds != 120 || got.PlayerStartSeconds != 0 {
		t.Fatalf("timeline = %#v, want a start at the keyframe at 120", got)
	}
}
