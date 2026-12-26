package handlers

import (
	"testing"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
)

// #3479: a client that lists only "aac" gets the xHE-AAC original. Once its
// decoder fails, no later plan of the attempt may copy that audio again,
// including one that follows an unrelated failure.
func TestReplanPlaybackV2DoesNotRepeatXHEAACAfterDecoderError(t *testing.T) {
	file := &models.MediaFile{
		ID: 42, ContentID: "book-1", BaseType: "audiobook", FilePath: writePlaybackTestMediaFile(t, "book.m4b"),
		Container: "mp4", CodecAudio: "aac", Bitrate: 128, AudioChannels: 2, Duration: 3600,
		AudioTracks: []models.AudioTrack{{Codec: "aac", Profile: "xHE-AAC", Channels: 2, Layout: "stereo", Default: true}},
	}
	handler := newKeyedPlaybackHandler(playback.NewSessionManager(0, 0), testPlaybackFileResolver{file: file})
	handler.ItemAccess = allowAllPlaybackItemAccess{}
	presetLocalRegistryV3(handler, playback.NewTransformationRegistryV3([]playback.TransformationSpecV3{
		{Name: playback.TransformationAudioToAACV3, RecipeVersion: playback.TransformationAudioToAACRecipeVersionV3, Available: true},
	}))
	start := v3HandlerStartRequest()
	start.ClientPlaybackContext.Deliveries[playback.DeliveryClassProgressiveV3] = playback.DeliveryCapabilityV3{Enabled: true, SupportedOnDevice: true}
	decision := startPlayableDecisionV2(t, handler, marshalV3StartRequest(t, start))
	sessionID := decision.SessionID
	if decision.PlaybackPlan.Delivery != playback.DeliveryOriginalHTTPV3 {
		t.Fatalf("start delivery = %s, want the original file", decision.PlaybackPlan.Delivery)
	}

	var attempted []string
	fail := func(id, classification string) playback.DecisionResponseV3 {
		t.Helper()
		plan := decision.PlaybackPlan
		attempted = append(attempted, plan.PlanAttemptKey)
		return replanPlaybackDecisionV2(t, handler, sessionID, playback.ReplanRequestV3{
			ProtocolVersion: playback.ProtocolV3, Operation: playback.ReplanOperationFailureRecoveryV3,
			PlaybackAttemptID: start.PlaybackAttemptID, ReplanRequestID: "replan-" + id, FailedPlanID: plan.PlanID,
			PlanAttemptID: "plan-attempt-" + id, PlanAttemptKey: plan.PlanAttemptKey, AttemptedPlanKeys: attempted,
			AttemptCount: len(attempted), QualityPreference: "original", PositionSeconds: 12,
			Failure:      playback.FailureV3{Classification: classification},
			Capabilities: start.Capabilities, ClientPlaybackContext: start.ClientPlaybackContext,
		})
	}

	decision = fail("decoder-0001", "decoder_error")
	if decision.PlaybackPlan == nil || decision.PlaybackPlan.Claims.Audio.Reason != "server_audio_adaptation" {
		t.Fatalf("replan after the decoder error = %#v, want converted audio", decision.PlaybackPlan)
	}
	if decision = fail("startup-0002", "startup_timeout"); decision.PlaybackPlan != nil {
		t.Fatalf("replan after the conversion failed = %s with audio %q, want a refusal", decision.PlaybackPlan.Delivery, decision.PlaybackPlan.Claims.Audio.Reason)
	}
}
