package handlers

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/directconn"
	"github.com/Silo-Server/silo-server/internal/playback"
)

// playableDecisionV3 is a stored playable decision whose primary stream URL is
// url and whose parallel range URL is parallel.
func playableDecisionV3(url, parallel string) playback.DecisionResponseV3 {
	return playback.DecisionResponseV3{
		ProtocolVersion: playback.ProtocolV3, Outcome: playback.OutcomePlayableV3, SessionID: "session-0001",
		PlaybackPlan: &playback.PlanV3{PlanID: "plan-0001", Stream: playback.StreamV3{URL: url, ParallelRangeURL: parallel}},
	}
}

// TestReplayGateV3: a replayed decision is replaced by a retryable
// replacement_required terminal only when its primary stream URL is a proxy's
// (absolute) and the device is now direct_only. A terminal or a relative URL,
// which the API host serves, passes without reading the device; parallel_range_url
// is never read; a device state that cannot be read is a 503 with Retry-After.
func TestReplayGateV3(t *testing.T) {
	const proxyURL = "https://proxy-1.example/stream/abc?st=token"
	for _, tc := range []struct {
		name     string
		decision playback.DecisionResponseV3
		policy   string
		// off makes the state answer ok=false, as the service does while
		// direct connections are off.
		off     bool
		readErr bool
		// wantReplaced is a replacement_required terminal; wantReads is the
		// number of device reads; wantUnavailable is the 503.
		wantReplaced, wantUnavailable bool
		wantReads                     int
	}{
		{name: "a terminal passes with no read", decision: playback.NewTerminalResponseV3("capacity_unavailable", "busy", true), policy: directPolicyDirectOnlyV3},
		{name: "a relative stream URL passes with no read", decision: playableDecisionV3("/stream/abc?st=token", ""), policy: directPolicyDirectOnlyV3},
		{name: "an absolute https proxy URL on a direct_only device", decision: playableDecisionV3(proxyURL, ""), policy: directPolicyDirectOnlyV3, wantReplaced: true, wantReads: 1},
		{name: "an absolute proxy URL on an automatic device passes", decision: playableDecisionV3(proxyURL, ""), policy: "automatic", wantReads: 1},
		{name: "an absolute proxy URL with direct connections off passes", decision: playableDecisionV3(proxyURL, ""), policy: directPolicyDirectOnlyV3, off: true, wantReads: 1},
		{name: "an absolute proxy URL with an unreadable state is a 503", decision: playableDecisionV3(proxyURL, ""), policy: directPolicyDirectOnlyV3, readErr: true, wantUnavailable: true, wantReads: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := &directStateV3{enrolled: !tc.off, device: directconn.DeviceDirect{Policy: tc.policy}}
			if tc.readErr {
				state.err = errors.New("store unavailable")
			}
			h := &PlaybackHandler{DirectState: state}
			ctx := context.WithValue(t.Context(), playbackConnectionDeviceContextKey{}, "tv-1")
			got, err := h.gateReplayV3(ctx, 1, tc.decision)
			if reads := state.deviceCalls(); reads != tc.wantReads {
				t.Errorf("device reads = %d, want %d", reads, tc.wantReads)
			}
			switch {
			case tc.wantUnavailable:
				var operationErr *PlaybackOperationError
				if !errors.As(err, &operationErr) || operationErr.Status != http.StatusServiceUnavailable || operationErr.Code != "dependency_unavailable" || operationErr.RetryAfter != directconn.RetryAfterSeconds {
					t.Fatalf("gate error = %v (%+v), want a 503 dependency_unavailable with Retry-After %d", err, operationErr, directconn.RetryAfterSeconds)
				}
			case err != nil:
				t.Fatalf("gate error = %v, want none", err)
			case tc.wantReplaced:
				if got.Terminal == nil || got.Terminal.Reason != "replacement_required" || !got.Terminal.Retryable || got.Terminal.Message == "" || got.PlaybackPlan != nil {
					t.Fatalf("decision = %+v, want terminal replacement_required (retryable, with a message, no plan)", got)
				}
			default:
				if !reflect.DeepEqual(got, tc.decision) {
					t.Fatalf("decision = %+v, want the stored decision %+v", got, tc.decision)
				}
			}
		})
	}
}

// requireReplacementRequiredV3 checks a replayed decision: the terminal the
// gate returns, not an error, with the stored row unchanged and the session
// still live.
func requireReplacementRequiredV3(t *testing.T, f *directStartV3, what string, got playback.DecisionResponseV3, err error, sessionID string, before *playback.AttemptRecordV3) {
	t.Helper()
	if err != nil || got.Terminal == nil || got.Terminal.Reason != "replacement_required" || !got.Terminal.Retryable || got.PlaybackPlan != nil {
		t.Fatalf("replayed %s answered %+v (error %v), want a terminal with reason replacement_required and retryable true", what, got, err)
	}
	after, readErr := f.handler.PlanStoreV3.GetAttempt(t.Context(), sessionID)
	if readErr != nil || !reflect.DeepEqual(before, after) {
		t.Fatalf("stored row after the replay = %+v (%v), want it unchanged: %+v", after, readErr, before)
	}
	if _, sessionErr := f.handler.sessionMgr.GetSession(sessionID); sessionErr != nil {
		t.Fatalf("the session after the replay: %v, want it still live", sessionErr)
	}
}

// A start whose stored decision is served by a proxy replays as a terminal
// once the device is direct_only; the stored row and the live session stay.
// The response is the usual 201 of a start, so it is a decision, not an error.
func TestStartReplayRefusesAStaleProxyDecision(t *testing.T) {
	state := &directStateV3{enrolled: true, device: directconn.DeviceDirect{Policy: "automatic"}}
	f := newDirectStartV3(t, state, 1)
	started, err := f.handler.StartPlaybackV2(newAuthorizedPlaybackContext(), f.caller, f.request)
	if err != nil || started.PlaybackPlan == nil || !strings.HasPrefix(started.PlaybackPlan.Stream.URL, f.planner.proxies[0].URL) {
		t.Fatalf("fixture: start = %+v (error %v), want a plan on the proxy", started, err)
	}
	before, err := f.handler.PlanStoreV3.GetAttempt(t.Context(), started.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	state.mu.Lock()
	state.device.Policy = directPolicyDirectOnlyV3
	state.mu.Unlock()
	replayed, err := f.handler.StartPlaybackV2(newAuthorizedPlaybackContext(), f.caller, f.request)
	requireReplacementRequiredV3(t, f, "start", replayed, err, started.SessionID, before)
}
