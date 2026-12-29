package handlers

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/Silo-Server/silo-server/internal/playback"
)

// A channel's player tries a program again only when it is told that the
// program may play later (docs/tv-api.md). While the storage of the file is
// offline a start and a replan of a channel say so; a library play, which can
// offer the viewer another title, gets the final answer. Once the storage is
// back without the file, a channel gets the final answer too.
func TestChannelPlayMayBeRetriedWhileItsStorageIsOffline(t *testing.T) {
	file := v3HandlerFixtureFile(t)
	library := filepath.Dir(file.FilePath)
	marker := &recordingMissingMarker{roots: []string{library}}
	handler := newKeyedPlaybackHandler(playback.NewSessionManager(0, 0), testPlaybackFileResolver{file: file})
	handler.SettingsRepo = &mutablePlaybackSettingsV3{values: map[string]string{}}
	handler.ItemAccess = allowAllPlaybackItemAccess{}
	handler.MissingMarker = marker
	handler.InstallationID = serviceInstallation

	channel := v3HandlerStartRequest()
	channel.Origin = playback.PlayOriginTVV3
	channel.ProgressPersistence = playback.ProgressPersistenceClientV3
	channel.StartPosition = new(float64(0))
	started := startPlayableDecisionV2(t, handler, marshalV3StartRequest(t, channel))
	planKey := playback.PlanAttemptKeyV3(*started.PlaybackPlan, channel.ClientPlaybackContext.Output.OutputContextID, nil)
	seek := playback.ReplanRequestV3{
		ProtocolVersion: playback.ProtocolV3, Operation: playback.ReplanOperationSeekReanchorV3,
		PlaybackAttemptID: channel.PlaybackAttemptID, FailedPlanID: started.PlaybackPlan.PlanID,
		PlanAttemptID: "plan-attempt-seek-0001", PlanAttemptKey: planKey, AttemptedPlanKeys: []string{planKey},
		AttemptCount: 1, QualityPreference: channel.QualityPreference,
		PositionSeconds: 30, SelectedTracks: started.PlaybackPlan.SelectedTracks,
		Capabilities: channel.Capabilities, ClientPlaybackContext: channel.ClientPlaybackContext,
	}

	start := func(origin playback.PlayOriginV3, attempt string) *PlaybackOperationError {
		t.Helper()
		request := channel
		request.Origin, request.PlaybackAttemptID = origin, attempt
		ctx := newAuthorizedPlaybackContext()
		httpRequest, err := http.NewRequestWithContext(ctx, http.MethodPost, "/api/v2/playback/start", http.NoBody)
		if err != nil {
			t.Fatal(err)
		}
		_, err = handler.StartPlaybackV2(ctx, playbackCallerFromRequestV2(httpRequest), request)
		refusal, ok := errors.AsType[*PlaybackOperationError](err)
		if !ok {
			t.Fatalf("start error = %v, want a refusal", err)
		}
		return refusal
	}
	replan := func(id string) *playback.TerminalV3 {
		t.Helper()
		request := seek
		request.ReplanRequestID = id
		terminal := replanPlaybackDecisionV2(t, handler, started.SessionID, request).Terminal
		if terminal == nil || terminal.Reason != "source_unavailable" {
			t.Fatalf("replan terminal = %#v, want source_unavailable", terminal)
		}
		return terminal
	}

	offline := library + "-offline"
	if err := os.Rename(library, offline); err != nil {
		t.Fatal(err)
	}
	if got := start(playback.PlayOriginTVV3, "attempt-channel-offline"); got.Status != http.StatusServiceUnavailable || got.Code != "unavailable" || got.RetryAfter != tvSourceRetrySeconds {
		t.Fatalf("channel start = %#v, want a 503 to retry after %d s", got, tvSourceRetrySeconds)
	}
	if got := start(playback.PlayOriginLibraryV3, "attempt-library-offline"); got.Status != http.StatusNotFound || got.RetryAfter != 0 {
		t.Fatalf("library start = %#v, want 404", got)
	}
	if got := replan("replan-channel-offline"); !got.Retryable {
		t.Fatalf("channel replan = %#v, want it retryable", got)
	}
	if len(marker.ids) != 0 {
		t.Fatalf("marked ids = %v while the storage was offline, want none", marker.ids)
	}

	if err := os.Mkdir(library, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(library, "another.mp4"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := replan("replan-channel-gone"); got.Retryable {
		t.Fatalf("channel replan = %#v after the file was deleted, want it final", got)
	}
	if got := start(playback.PlayOriginTVV3, "attempt-channel-gone"); got.Status != http.StatusNotFound || len(marker.ids) != 1 {
		t.Fatalf("channel start = %#v with marked ids %v after the file was deleted, want 404 and one mark", got, marker.ids)
	}
}
