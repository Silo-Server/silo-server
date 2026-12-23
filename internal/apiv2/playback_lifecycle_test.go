package apiv2

import (
	"encoding/json"
	"net/http"
	"os"
	"testing"
)

func playbackReplanFixture(t *testing.T) map[string]any {
	t.Helper()
	data, err := os.ReadFile("../playback/testdata/protocol_v3/start_request.json")
	if err != nil {
		t.Fatal(err)
	}
	var start map[string]any
	if err := json.Unmarshal(data, &start); err != nil {
		t.Fatal(err)
	}
	return map[string]any{
		"installation_id":         playbackTestInstallation,
		"protocol_version":        3,
		"operation":               "seek_reanchor",
		"playback_attempt_id":     "attempt-0123456789",
		"replan_request_id":       "replan-0123456789",
		"failed_plan_id":          "plan-0123456789",
		"plan_attempt_id":         "plan-attempt-0123",
		"plan_attempt_key":        "v3:0123456789abcdef",
		"attempted_plan_keys":     []string{},
		"attempt_count":           1,
		"quality_preference":      "auto",
		"position_seconds":        120.5,
		"metered":                 false,
		"selected_tracks":         map[string]any{},
		"client_capabilities":     start["client_capabilities"],
		"client_playback_context": start["client_playback_context"],
	}
}

func playbackReplanFixtureCases() []fixtureCase {
	var start map[string]any
	fixturePlaybackRead("start_request.json", &start)
	replan := map[string]any{
		"installation_id": playbackTestInstallation, "protocol_version": 3, "operation": "seek_reanchor",
		"playback_attempt_id": "attempt-0123456789", "replan_request_id": "replan-0123456789", "failed_plan_id": "plan-0123456789",
		"plan_attempt_id": "plan-attempt-0123", "plan_attempt_key": "v3:0123456789abcdef", "attempted_plan_keys": []string{}, "attempt_count": 1,
		"quality_preference": "auto", "position_seconds": 120.5, "metered": false, "selected_tracks": map[string]any{},
		"client_capabilities": start["client_capabilities"], "client_playback_context": start["client_playback_context"],
	}
	session := "11111111-1111-4111-8111-111111111111"
	return []fixtureCase{
		{name: "playback_replan_reanchored", operationID: "replanPlayback", method: http.MethodPost, path: Prefix + "/playback/" + session + "/replan", body: fixturePlaybackJSON(replan), schema: "#/components/schemas/PlaybackDecision", scenario: "A seek re-anchor answers a whole replacement plan with opaque identifiers; track, quality and output changes use the same operation.", status: 200, headers: viewerHeaders(), assertHeaders: []string{"Content-Type", "Cache-Control"}},
	}
}
