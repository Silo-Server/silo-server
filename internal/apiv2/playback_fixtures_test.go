package apiv2

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"testing"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/playback"
)

type fixturePlaybackService struct{ fakePlaybackService }

func (f *fixturePlaybackService) PlaybackCapabilities(ctx context.Context, userID int, profileID string) (handlers.PlaybackCapabilitiesView, error) {
	if profileID == "p-primary" {
		return handlers.PlaybackCapabilitiesView{Revision: "playback-unconfigured", State: "not_configured", ProtocolVersions: []int{}, Features: []string{}, Deliveries: []playback.DeliveryV3{}}, nil
	}
	view, err := f.fakePlaybackService.PlaybackCapabilities(ctx, userID, profileID)
	view.Features = append(fixtureInitialPlaybackFeatures(), playback.FeatureBufferingQualityV1, playback.FeaturePlaybackPlanSummaryV1, playback.FeatureConnectionSpeedV1, playback.FeatureConnectionRecoveryV1)
	// The defaults, with a target from a library whose 99.9th percentile is
	// 91 Mbps.
	view.BandwidthProbeAutomatic, view.BandwidthProbeMaxAgeSeconds, view.BandwidthProbeTargetKbps = true, 7*24*60*60, 113750
	return view, err
}
func (f *fixturePlaybackService) StartPlaybackV2(ctx context.Context, caller handlers.PlaybackCaller, request playback.StartRequestV3) (playback.DecisionResponseV3, error) {
	if caller.InstallationID != playbackTestInstallation {
		return playback.DecisionResponseV3{}, &handlers.PlaybackOperationError{Status: 409, Code: "installation_changed", Message: "Playback installation changed; refresh capabilities"}
	}
	return f.fakePlaybackService.StartPlaybackV2(ctx, caller, request)
}
func (f *fixturePlaybackService) ApplyProgressV2(_ context.Context, _ handlers.PlaybackCaller, _ string, command handlers.PlaybackProgressCommand) (handlers.PlaybackMutationView, error) {
	if command.Sequence == 42 && command.Position != 120 {
		return handlers.PlaybackMutationView{}, &handlers.PlaybackOperationError{Status: 409, Code: "progress_conflict", Message: "The sequence already has different progress"}
	}
	outcome := "applied"
	if command.Sequence < 42 {
		outcome = "stale_sample"
	}
	return handlers.PlaybackMutationView{Outcome: outcome, Accepted: &handlers.PlaybackAcceptedProgress{Sequence: 42, Position: 120, IsPaused: false}}, nil
}
func (f *fixturePlaybackService) StopPlaybackV2(_ context.Context, _ handlers.PlaybackCaller, _ string, command handlers.PlaybackStopCommand) (handlers.PlaybackMutationView, error) {
	outcome := "stopped"
	if command.StopID == playbackTestStop {
		outcome = "replayed"
	}
	return handlers.PlaybackMutationView{Outcome: outcome, Accepted: &handlers.PlaybackAcceptedProgress{Sequence: 42, Position: 120, IsPaused: false}, StopID: command.StopID, HistoryID: "33333333-3333-4333-8333-333333333333"}, nil
}
func (f *fixturePlaybackService) ReplanPlaybackV2(ctx context.Context, caller handlers.PlaybackCaller, session string, command handlers.PlaybackReplanCommand) (playback.DecisionResponseV3, error) {
	return f.fakePlaybackService.ReplanPlaybackV2(ctx, caller, session, command)
}
func (f *fixturePlaybackService) ReportRouteEventV2(_ context.Context, _ handlers.PlaybackCaller, _ handlers.PlaybackRouteEventCommand) error {
	return nil
}
func fixturePlayback() PlaybackService {
	service := &fixturePlaybackService{}
	fixturePlaybackRead("decision_response.json", &service.response)
	service.response.ServerFeatures = fixtureInitialPlaybackFeatures()
	return service
}
func fixturePlaybackRead(name string, out any) {
	data, err := os.ReadFile("../playback/testdata/protocol_v3/" + name)
	if err != nil {
		panic(err)
	}
	if err := json.Unmarshal(data, out); err != nil {
		panic(err)
	}
}
func fixturePlaybackJSON(value any) string {
	data, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	return string(data)
}
func playbackFixtureCases() []fixtureCase {
	var start map[string]any
	fixturePlaybackRead("start_request.json", &start)
	start["file_id"] = "42"
	start["profile_id"] = "p-owner"
	start["installation_id"] = playbackTestInstallation
	startBody := fixturePlaybackJSON(start)
	start["protocol_version"] = 2
	invalidBody := fixturePlaybackJSON(start)
	start["protocol_version"] = 3
	start["installation_id"] = "99999999-9999-4999-8999-999999999999"
	mismatchBody := fixturePlaybackJSON(start)
	session := "11111111-1111-4111-8111-111111111111"
	cases := []fixtureCase{}
	add := func(name, id, method, path, body, schema, scenario string, status int, headers map[string]string) {
		cases = append(cases, fixtureCase{name: name, operationID: id, method: method, path: Prefix + "/playback" + path, body: body, schema: "#/components/schemas/" + schema, scenario: scenario, status: status, headers: headers, assertHeaders: []string{"Content-Type", "Cache-Control"}})
	}
	add("playback_capability_unconfigured", "getPlaybackCapabilities", http.MethodGet, "/capabilities", "", "PlaybackCapabilities", "Playback remains discoverable while its runtime is not configured.", 200, with(bearer(adminToken), "X-Profile-Id", "p-primary"))
	add("playback_capability_available", "getPlaybackCapabilities", http.MethodGet, "/capabilities", "", "PlaybackCapabilities", "The viewer receives the installation identifier, protocol versions, features and deliveries.", 200, viewerHeaders())
	add("playback_start_opaque_ids", "startPlayback", http.MethodPost, "/start", startBody, "PlaybackDecision", "A synthetic protocol-v3 plan represents every media file identifier as an opaque string.", 201, viewerHeaders())
	for _, sequence := range []int{42, 41} {
		name := "playback_progress_applied"
		if sequence == 41 {
			name = "playback_progress_stale"
		}
		add(name, "updatePlaybackProgress", http.MethodPost, "/"+session+"/progress", fixturePlaybackJSON(map[string]any{"installation_id": playbackTestInstallation, "sequence": sequence, "position": 120, "is_paused": false}), "PlaybackMutation", "Sequenced progress returns the committed accepted tuple, including after a stale sample.", 200, viewerHeaders())
	}
	for _, stop := range []struct {
		name, id, scenario string
	}{
		{"playback_stop_completed", "44444444-4444-4444-8444-444444444444", "The first stop of a session applies the optional final sample and returns the stored receipt."},
		{"playback_stop_replayed", playbackTestStop, "Every later stop of the same session replays the stored receipt, whatever stop id it carries."},
	} {
		add(stop.name, "stopPlayback", http.MethodDelete, "/"+session, fixturePlaybackJSON(map[string]any{"installation_id": playbackTestInstallation, "stop_id": stop.id}), "PlaybackMutation", stop.scenario, 200, viewerHeaders())
	}
	add("playback_progress_conflict", "updatePlaybackProgress", http.MethodPost, "/"+session+"/progress", fixturePlaybackJSON(map[string]any{"installation_id": playbackTestInstallation, "sequence": 42, "position": 121, "is_paused": false}), "Problem", "An equal sequence with a different sample is a conflict the client must not retry.", 409, viewerHeaders())
	add("playback_installation_changed", "startPlayback", http.MethodPost, "/start", mismatchBody, "Problem", "A different installation requires capability discovery before starting a new attempt.", 409, viewerHeaders())
	add("playback_invalid_protocol", "startPlayback", http.MethodPost, "/start", invalidBody, "Problem", "Protocol-version validation uses the v2 422 status.", 422, viewerHeaders())
	return cases
}

// A fixed feature list keeps the fixture bodies stable across feature
// additions in internal/playback; the real list is playback.ServerFeaturesV3.
func fixtureInitialPlaybackFeatures() []string {
	return []string{playback.FeaturePlaybackPlanV3, playback.FeatureNeutralContractV3,
		playback.FeatureLayoutPassthrough, playback.FeatureDeviceQuirksV3,
		playback.FeatureOutputDisplayEvidenceV3, playback.FeatureDirectStreamResumeV3,
		playback.FeatureSoftwareVideoDecodeV3, playback.FeaturePlanSourceDurationV3,
		"sequenced_progress_v1"}
}

// playbackOriginFixtureCases are the starts that carry the optional origin
// label: one after tuning a TV channel, and the two the label makes invalid.
func playbackOriginFixtureCases() []fixtureCase {
	var start map[string]any
	fixturePlaybackRead("tv-start_request.json", &start)
	start["file_id"], start["profile_id"], start["installation_id"] = "42", "p-owner", playbackTestInstallation
	tvBody := fixturePlaybackJSON(start)
	start["origin"] = "cinema"
	unknownBody := fixturePlaybackJSON(start)
	start["origin"], start["progress_persistence"] = "tv", "server"
	serverProgressBody := fixturePlaybackJSON(start)
	add := func(name, body, schema, scenario string, status int) fixtureCase {
		return fixtureCase{name: name, operationID: "startPlayback", method: http.MethodPost, path: Prefix + "/playback/start", body: body,
			schema: "#/components/schemas/" + schema, scenario: scenario, status: status, headers: viewerHeaders(), assertHeaders: []string{"Content-Type", "Cache-Control"}}
	}
	return []fixtureCase{
		add("playback_start_tv", tvBody, "PlaybackDecision", "A start after tuning a TV channel: the tuned position, client-owned progress, the tuned file pinned, and origin tv. The plan is the one the same start gets without the label.", 201),
		add("playback_start_unknown_origin", unknownBody, "Problem", "An origin the server does not know is a validation failure naming the member.", 422),
		add("playback_start_tv_server_progress", serverProgressBody, "Problem", "A TV play that would write the channel's position as the title's resume point is refused: origin tv requires progress_persistence client.", 422),
	}
}

func remotePlaybackFixtureCases() []fixtureCase {
	cases := []fixtureCase{}
	add := func(name, id, method, path, body, schema, scenario string, status int, headers map[string]string) {
		cases = append(cases, fixtureCase{name: name, operationID: id, method: method, path: Prefix + "/playback" + path, body: body, schema: "#/components/schemas/" + schema, scenario: scenario, status: status, headers: headers, assertHeaders: []string{"Content-Type", "Cache-Control"}})
	}
	add("remote_sync", "syncRemotePlayback", http.MethodPost, "/remote/sync", `{"name":"Office","platform":"tvos"}`, "RemoteSnapshot", "An idle TV registers for this profile. Every collection is present.", 200, viewerHeaders())
	add("remote_sync_channel", "syncRemotePlayback", http.MethodPost, "/remote/sync", `{"name":"Office","platform":"tvos","features":["channels"],"session_id":"44444444-4444-4444-8444-444444444444","channel_id":"ch-5"}`, "RemoteSnapshot", "A TV that plays a channel. session_id is the viewing ID, and the server adds the channel's name and number.", 200, viewerHeaders())
	cases[len(cases)-1].deps = func(_ *testing.T, deps *Dependencies) { wireRemoteChannel(deps) }
	add("remote_operation", "requestRemotePlayback", http.MethodPost, "/remote/operations", `{"id":"22222222-2222-4222-8222-222222222222","action":"move","source_id":"33333333-3333-4333-8333-333333333333","session_id":"44444444-4444-4444-8444-444444444444","target_ids":["11111111-1111-4111-8111-111111111111"]}`, "RemoteSnapshot", "A move remains pending until the destination presents the requested file.", 200, viewerHeaders())
	cases = append(cases, fixtureCase{name: "remote_response_expired", operationID: "respondRemotePlayback", method: http.MethodPost, path: Prefix + "/playback/remote/responses", body: `{"command_id":"22222222-2222-4222-8222-222222222222","result":"ready"}`, schema: "#/components/schemas/Problem", scenario: "A command that has expired cannot be claimed.", status: 404, headers: viewerHeaders(), assertHeaders: []string{"Content-Type"}})
	return cases
}
