package apiv2

import (
	"context"
	"encoding/json"
	"os"
	"testing"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/playback"
)

const playbackTestInstallation = "11111111-1111-4111-8111-111111111111"
const playbackTestStop = "22222222-2222-4222-8222-222222222222"

type fakePlaybackService struct {
	calls    int
	caller   handlers.PlaybackCaller
	request  playback.StartRequestV3
	replan   handlers.PlaybackReplanCommand
	event    handlers.PlaybackRouteEventCommand
	session  string
	response playback.DecisionResponseV3
	err      error
}

func (f *fakePlaybackService) PlaybackCapabilities(context.Context, int, string) (handlers.PlaybackCapabilitiesView, error) {
	return handlers.PlaybackCapabilitiesView{InstallationID: playbackTestInstallation, Revision: "cap-1", State: "available", Allowed: true, ProtocolVersions: []int{3}, Features: []string{"sequenced_progress_v1"}, Deliveries: []playback.DeliveryV3{playback.DeliveryOriginalHTTPV3, playback.DeliveryTranscodeHLSV3}}, f.err
}
func (f *fakePlaybackService) StartPlaybackV2(_ context.Context, caller handlers.PlaybackCaller, request playback.StartRequestV3) (playback.DecisionResponseV3, error) {
	f.calls++
	f.caller = caller
	f.request = request
	return f.response, f.err
}
func (f *fakePlaybackService) ApplyProgressV2(_ context.Context, caller handlers.PlaybackCaller, session string, command handlers.PlaybackProgressCommand) (handlers.PlaybackMutationView, error) {
	panic("unused")
}
func (f *fakePlaybackService) ReplanPlaybackV2(_ context.Context, caller handlers.PlaybackCaller, session string, command handlers.PlaybackReplanCommand) (playback.DecisionResponseV3, error) {
	f.calls++
	f.caller = caller
	f.session = session
	f.replan = command
	return f.response, f.err
}
func (f *fakePlaybackService) ReportRouteEventV2(_ context.Context, caller handlers.PlaybackCaller, command handlers.PlaybackRouteEventCommand) error {
	f.calls++
	f.caller = caller
	f.event = command
	return f.err
}
func (f *fakePlaybackService) StopPlaybackV2(_ context.Context, caller handlers.PlaybackCaller, session string, command handlers.PlaybackStopCommand) (handlers.PlaybackMutationView, error) {
	panic("unused")
}

func playbackStartFixture(t *testing.T) map[string]any {
	t.Helper()
	data, err := os.ReadFile("../playback/testdata/protocol_v3/start_request.json")
	if err != nil {
		t.Fatal(err)
	}
	var body map[string]any
	if err := json.Unmarshal(data, &body); err != nil {
		t.Fatal(err)
	}
	body["file_id"] = "42"
	body["profile_id"] = "p-owner"
	body["installation_id"] = playbackTestInstallation
	return body
}
func playbackJSON(t *testing.T, value any) string {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}
