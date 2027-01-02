package handlers

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
)

const (
	audioConvertedV3 = "server_audio_adaptation"
	audioCopiedV3    = "client_decode_supported"
	audioRefusedV3   = "refused"
)

func xheAACHandler(t *testing.T, file *models.MediaFile) (*PlaybackHandler, playback.StartRequestV3) {
	t.Helper()
	handler := newKeyedPlaybackHandler(playback.NewSessionManager(0, 0), testPlaybackFileResolver{file: file})
	handler.ItemAccess = allowAllPlaybackItemAccess{}
	presetLocalRegistryV3(handler, playback.NewTransformationRegistryV3([]playback.TransformationSpecV3{
		{Name: playback.TransformationAudioToAACV3, RecipeVersion: playback.TransformationAudioToAACRecipeVersionV3, Available: true},
	}))
	start := v3HandlerStartRequest()
	start.ClientPlaybackContext.Deliveries[playback.DeliveryClassProgressiveV3] = playback.DeliveryCapabilityV3{Enabled: true, SupportedOnDevice: true}
	return handler, start
}

func xheAACBook(t *testing.T, tracks ...models.AudioTrack) *models.MediaFile {
	t.Helper()
	return &models.MediaFile{
		ID: 42, ContentID: "book-1", BaseType: "audiobook", FilePath: writePlaybackTestMediaFile(t, "book.m4b"),
		Container: "mp4", CodecAudio: tracks[0].Codec, Bitrate: 128, AudioChannels: 2, Duration: 3600, AudioTracks: tracks,
	}
}

// xheAACAttempt is an attempt by a client that lists only "aac", so it starts
// with the xHE-AAC original.
type xheAACAttempt struct {
	handler   *PlaybackHandler
	start     playback.StartRequestV3
	sessionID string
	plan      *playback.PlanV3
	attempted []string
}

func startXHEAACAttempt(t *testing.T) *xheAACAttempt {
	t.Helper()
	handler, start := xheAACHandler(t, xheAACBook(t, models.AudioTrack{Codec: "aac", Profile: "xHE-AAC", Channels: 2, Layout: "stereo", Default: true}))
	decision := startPlayableDecisionV2(t, handler, marshalV3StartRequest(t, start))
	if decision.PlaybackPlan.Delivery != playback.DeliveryOriginalHTTPV3 {
		t.Fatalf("start delivery = %s, want the original file", decision.PlaybackPlan.Delivery)
	}
	return &xheAACAttempt{handler: handler, start: start, sessionID: decision.SessionID, plan: decision.PlaybackPlan}
}

// replan checks what the plan after one replan does with the audio.
func (a *xheAACAttempt) replan(t *testing.T, operation playback.ReplanOperationV3, classification, output, want string) {
	t.Helper()
	a.attempted = append(a.attempted, a.plan.PlanAttemptKey)
	id := fmt.Sprintf("%s-%04d", operation, len(a.attempted))
	a.start.ClientPlaybackContext.Output.OutputContextID = output
	decision := replanPlaybackDecisionV2(t, a.handler, a.sessionID, playback.ReplanRequestV3{
		ProtocolVersion: playback.ProtocolV3, Operation: operation,
		PlaybackAttemptID: a.start.PlaybackAttemptID, ReplanRequestID: "replan-" + id, FailedPlanID: a.plan.PlanID,
		PlanAttemptID: "plan-attempt-" + id, PlanAttemptKey: a.plan.PlanAttemptKey, AttemptedPlanKeys: a.attempted,
		AttemptCount: len(a.attempted), QualityPreference: "original", PositionSeconds: 12, SelectedTracks: a.plan.SelectedTracks,
		Failure:      playback.FailureV3{Classification: classification},
		Capabilities: a.start.Capabilities, ClientPlaybackContext: a.start.ClientPlaybackContext,
	})
	got := audioRefusedV3
	if decision.PlaybackPlan != nil { // a refusal leaves the current plan in place
		a.plan = decision.PlaybackPlan
		got = a.plan.Claims.Audio.Reason
	}
	if got != want {
		t.Fatalf("audio after %s %q = %s, want %s", operation, classification, got, want)
	}
}

// #3479: once a decoder fails on xHE-AAC, no later plan on that output may copy
// it again, including one that follows an unrelated failure. A new output is
// judged by what the client says about it.
func TestReplanPlaybackV2DoesNotRepeatXHEAACAfterDecoderError(t *testing.T) {
	for _, test := range []struct {
		name string
		// failure is how the client reports the decoder error.
		failure playback.ReplanOperationV3

		operation      playback.ReplanOperationV3
		classification string
		output         string
		want           string
	}{
		{name: "then another failure", failure: playback.ReplanOperationFailureRecoveryV3, operation: playback.ReplanOperationFailureRecoveryV3, classification: "startup_timeout", output: "route-1", want: audioRefusedV3},
		{name: "after a seek", failure: playback.ReplanOperationSeekFailureRecoveryV3, operation: playback.ReplanOperationFailureRecoveryV3, classification: "startup_timeout", output: "route-1", want: audioRefusedV3},
		{name: "then a refresh of the same output", failure: playback.ReplanOperationFailureRecoveryV3, operation: playback.ReplanOperationOutputChangeV3, output: "route-1", want: audioConvertedV3},
		{name: "then a new output", failure: playback.ReplanOperationFailureRecoveryV3, operation: playback.ReplanOperationOutputChangeV3, output: "route-2", want: audioCopiedV3},
		{name: "then a new output reported as a failure", failure: playback.ReplanOperationFailureRecoveryV3, operation: playback.ReplanOperationFailureRecoveryV3, classification: "output_route_changed", output: "route-2", want: audioCopiedV3},
	} {
		t.Run(test.name, func(t *testing.T) {
			attempt := startXHEAACAttempt(t)
			attempt.replan(t, test.failure, "decoder_error", "route-1", audioConvertedV3)
			attempt.replan(t, test.operation, test.classification, test.output, test.want)
		})
	}
}

// A failure on the old output can arrive with the request that names a new one.
// It says nothing about the new output, which can still fail in its turn.
func TestReplanPlaybackV2KeepsAnOldOutputsDecoderErrorOffTheNewOne(t *testing.T) {
	attempt := startXHEAACAttempt(t)
	attempt.replan(t, playback.ReplanOperationFailureRecoveryV3, "decoder_error", "route-2", audioCopiedV3)
	attempt.replan(t, playback.ReplanOperationFailureRecoveryV3, "decoder_error", "route-2", audioConvertedV3)
}

// busySessions has no room for a conversion.
type busySessions struct{ SessionManagerInterface }

func (busySessions) CheckReplacementAllowed(context.Context, string, playback.PlayMethod, bool) error {
	return playback.ErrTooManyTranscodes
}

// The decoder's failure outlives a recovery that found nothing to play, whether
// the planner refused or its plan could not start. A refresh of the same output
// must not send the original again.
func TestReplanPlaybackV2RemembersADecoderErrorThroughATerminal(t *testing.T) {
	for _, test := range []struct {
		name string
		// refuse makes the recovery end in a terminal, until allow.
		refuse func(handler *PlaybackHandler) (allow func())
		// want is the audio once a replan can be planned again.
		want string
	}{
		{name: "planner", want: audioRefusedV3, refuse: func(handler *PlaybackHandler) func() {
			handler.sessionMgr.(*playback.SessionManager).SetLimitProvider(func(context.Context, int) (playback.SessionLimits, error) {
				return playback.SessionLimits{TranscodingDisabled: true, AudioTranscodingDisabled: true}, nil
			})
			return func() {}
		}},
		{name: "admission", want: audioConvertedV3, refuse: func(handler *PlaybackHandler) func() {
			sessions := handler.sessionMgr
			handler.sessionMgr = busySessions{sessions}
			return func() { handler.sessionMgr = sessions }
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			attempt := startXHEAACAttempt(t)
			original := *attempt.plan
			allow := test.refuse(attempt.handler)

			attempt.replan(t, playback.ReplanOperationFailureRecoveryV3, "decoder_error", "route-1", audioRefusedV3)

			record, err := attempt.handler.PlanStoreV3.GetAttempt(t.Context(), attempt.sessionID)
			if err != nil {
				t.Fatal(err)
			}
			if record.CurrentPlanID != original.PlanID || record.CurrentPlan.Stream.URL != original.Stream.URL {
				t.Errorf("the refused recovery changed the current plan to %s", record.CurrentPlanID)
			}
			allow()
			attempt.replan(t, playback.ReplanOperationOutputChangeV3, "", "route-1", test.want)
			attempt.replan(t, playback.ReplanOperationOutputChangeV3, "", "route-2", audioCopiedV3)
		})
	}
}

// Each candidate start track gets its own decode check, not the one for the
// track the viewer's preferences chose.
func TestPlayableStartAudioV3ChecksTheTrackItPlans(t *testing.T) {
	dir := t.TempDir()
	ffmpeg, calls := filepath.Join(dir, "ffmpeg"), filepath.Join(dir, "calls")
	if err := os.WriteFile(ffmpeg, []byte("#!/bin/sh\necho \"$@\" >>'"+calls+"'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	file := xheAACBook(t,
		models.AudioTrack{Codec: "truehd", Channels: 2, Layout: "stereo", Language: "eng", Default: true},
		models.AudioTrack{Codec: "aac", Profile: "xHE-AAC", Channels: 2, Layout: "stereo", Language: "eng"},
	)
	handler, request := xheAACHandler(t, file)
	handler.PlaybackConfig = func() config.PlaybackConfig {
		return config.PlaybackConfig{FFmpegPath: ffmpeg, TranscodeEnabled: true}
	}
	request.ClientPlaybackContext = playback.WithoutXHEAACV3(request.ClientPlaybackContext)

	handler.playableStartAudioV3(t.Context(), request, file, file, 0, playback.PlannerSettingsV3{TranscodeEnabled: true})

	asked, err := os.ReadFile(calls)
	if err != nil {
		t.Fatalf("no decode check ran: %v", err)
	}
	if !strings.Contains(string(asked), "-map 0:a:1 ") || strings.Contains(string(asked), "0:a:0") {
		t.Fatalf("decode checks = %q, want only the xHE-AAC track", asked)
	}
}
