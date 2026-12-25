package apiv2

import (
	"context"
	"maps"
	"net/http"
	"testing"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/watchtogether"
)

const partyGuestTestPass = "guest-pass"

var partyGuestTestPrincipal = watchtogether.GuestPrincipal{GuestID: "66666666-6666-4666-8666-666666666666", RoomID: "room", HostUserID: 1, HostProfileID: "p-owner"}

type fakePartyGuestSeats struct{}

func (fakePartyGuestSeats) AuthenticateGuest(_ context.Context, pass string) (watchtogether.GuestPrincipal, error) {
	if pass != partyGuestTestPass {
		return watchtogether.GuestPrincipal{}, watchtogether.ErrGuestUnknown
	}
	return partyGuestTestPrincipal, nil
}

type fakePartyGuestPlayback struct {
	calls    int
	revision int64
	request  playback.StartRequestV3
	err      error
}

func (f *fakePartyGuestPlayback) Capabilities(context.Context, watchtogether.GuestPrincipal) (handlers.PlaybackCapabilitiesView, error) {
	return handlers.PlaybackCapabilitiesView{InstallationID: playbackTestInstallation, Revision: "cap-1", State: "available", Allowed: true,
		ProtocolVersions: []int{3}, Features: []string{playback.FeaturePlaybackPlanV3}, Deliveries: []playback.DeliveryV3{playback.DeliveryOriginalHTTPV3}}, nil
}
func (f *fakePartyGuestPlayback) Start(_ context.Context, _ watchtogether.GuestPrincipal, _ handlers.PlaybackCaller, revision int64, request playback.StartRequestV3) (playback.DecisionResponseV3, error) {
	f.calls++
	f.revision, f.request = revision, request
	return playback.NewTerminalResponseV3("capacity_unavailable", "busy", true), f.err
}
func (f *fakePartyGuestPlayback) Replan(context.Context, watchtogether.GuestPrincipal, handlers.PlaybackCaller, string, handlers.PlaybackReplanCommand) (playback.DecisionResponseV3, error) {
	f.calls++
	return playback.DecisionResponseV3{}, f.err
}
func (f *fakePartyGuestPlayback) Progress(context.Context, watchtogether.GuestPrincipal, handlers.PlaybackCaller, string, handlers.PlaybackProgressCommand) (handlers.PlaybackMutationView, error) {
	f.calls++
	return handlers.PlaybackMutationView{Outcome: "applied"}, f.err
}
func (f *fakePartyGuestPlayback) Stop(context.Context, watchtogether.GuestPrincipal, handlers.PlaybackCaller, string, handlers.PlaybackStopCommand) (handlers.PlaybackMutationView, error) {
	f.calls++
	return handlers.PlaybackMutationView{Outcome: "stopped"}, f.err
}
func (f *fakePartyGuestPlayback) RouteEvent(context.Context, watchtogether.GuestPrincipal, handlers.PlaybackCaller, handlers.PlaybackRouteEventCommand) error {
	f.calls++
	return f.err
}

func partyGuestTestHandler(t *testing.T) (http.Handler, *fakePartyGuestPlayback) {
	t.Helper()
	deps, _ := catalogDeps(t)
	service := &fakePartyGuestPlayback{}
	deps.PartyGuestAuth = apimw.NewPartyGuestAuth(fakePartyGuestSeats{})
	deps.WatchPartyGuestPlayback = service
	return newTestHandler(t, deps), service
}

func partyGuestStartBody(t *testing.T) map[string]any {
	t.Helper()
	body := playbackStartFixture(t)
	delete(body, "file_id")
	delete(body, "profile_id")
	body["selection_revision"] = 3
	return body
}

func TestWatchPartyGuestPlaybackRequests(t *testing.T) {
	const base = Prefix + "/watch-party-guest/playback"
	h, service := partyGuestTestHandler(t)
	started := do(t, h, http.MethodPost, base+"/start", playbackJSON(t, partyGuestStartBody(t)), bearer(partyGuestTestPass))
	if started.Code != http.StatusCreated || service.calls != 1 || service.revision != 3 || service.request.FileID != 0 || service.request.ProfileID != "" {
		t.Fatalf("start: %d %s; calls %d, revision %d, file %d, profile %q", started.Code, started.Body.String(), service.calls, service.revision, service.request.FileID, service.request.ProfileID)
	}

	var replan map[string]any
	fixturePlaybackRead("replan_request.json", &replan)
	replan["installation_id"] = playbackTestInstallation
	progress := map[string]any{"installation_id": playbackTestInstallation, "sequence": 1, "position": 5, "is_paused": false}
	stop := map[string]any{"installation_id": playbackTestInstallation, "stop_id": playbackTestStop}
	event := map[string]any{"installation_id": playbackTestInstallation, "event_id": playbackTestEvent, "protocol_version": 3,
		"playback_attempt_id": "attempt-golden-0001", "event": "first_frame", "diagnostics": map[string]string{}}

	const session = "/" + deliveryTestSession
	for _, operation := range []struct {
		method, path string
		body         map[string]any
		malformed    []map[string]any
	}{
		{http.MethodPost, "/start", partyGuestStartBody(t), []map[string]any{
			{"file_id": "42"}, {"profile_id": "p-owner"}, {"watch_party_preparation": map[string]any{}},
			{"selection_revision": nil}, {"selection_revision": "3"}, {"selection_revision": -1}, {"selection_revision": []int{3}},
			{"playback_attempt_id": "short"}, {"playback_attempt_id": 7}, {"installation_id": ""},
			{"client_features": "playback_plan_v3"}, {"client_features": [][]string{{"playback_plan_v3"}}},
			{"protocol_version": 2}, {"client_capabilities": []any{}}, {"client_playback_context": nil},
			{"start_position": -1}, {"audio_track_index": "0"}, {"bandwidth_estimate_source": "probe"},
		}},
		{http.MethodPost, session + "/replan", replan, []map[string]any{
			{"operation": "restart"}, {"attempt_count": 0}, {"position_seconds": -1}, {"position_seconds": "5"},
			{"selected_tracks": []any{}}, {"attempted_plan_keys": [][]string{{"plan-key-0001"}}}, {"protocol_version": 2}, {"replan_request_id": nil},
		}},
		{http.MethodPost, session + "/progress", progress, []map[string]any{
			{"sequence": 0}, {"sequence": 1.5}, {"position": nil}, {"position": []int{5}}, {"is_paused": "no"},
		}},
		{http.MethodDelete, session, stop, []map[string]any{
			{"stop_id": "not-a-uuid"}, {"stop_id": []string{playbackTestStop}}, {"sequence": 4}, {"position": 5},
		}},
		{http.MethodPost, "/route-events", event, []map[string]any{
			{"event": "unknown"}, {"event_id": "not-a-uuid"}, {"diagnostics": []any{}}, {"diagnostics": map[string]any{"a": map[string]any{"b": 1}}},
		}},
	} {
		send := func(body string, headers map[string]string) int {
			return do(t, h, operation.method, base+operation.path, body, headers).Code
		}
		service.calls = 0
		if code := send(playbackJSON(t, operation.body), bearer(partyGuestTestPass)); code >= 300 || service.calls != 1 {
			t.Errorf("%s %s: status %d, calls %d, want one accepted request", operation.method, operation.path, code, service.calls)
		}
		service.calls = 0
		for _, change := range operation.malformed {
			body := maps.Clone(operation.body)
			maps.Copy(body, change)
			if code := send(playbackJSON(t, body), bearer(partyGuestTestPass)); code < 400 || code >= 500 {
				t.Errorf("%s %s with %v: status %d, want 4xx", operation.method, operation.path, change, code)
			}
		}
		for _, body := range []string{"", "[]", `"x"`, "{"} {
			if code := send(body, bearer(partyGuestTestPass)); code < 400 || code >= 500 {
				t.Errorf("%s %s with body %q: status %d, want 4xx", operation.method, operation.path, body, code)
			}
		}
		if code := send(playbackJSON(t, operation.body), viewerHeaders()); code != http.StatusUnauthorized {
			t.Errorf("%s %s with an account token: status %d, want 401", operation.method, operation.path, code)
		}
		if service.calls != 0 {
			t.Errorf("%s %s: %d refused requests reached playback", operation.method, operation.path, service.calls)
		}
	}
	for _, path := range []string{"/not-a-uuid/progress", "/not-a-uuid/replan"} {
		body := progress
		if path == "/not-a-uuid/replan" {
			body = replan
		}
		service.err = &handlers.PlaybackOperationError{Status: http.StatusBadRequest, Code: "invalid_request", Message: "Invalid session"}
		if code := do(t, h, http.MethodPost, base+path, playbackJSON(t, body), bearer(partyGuestTestPass)).Code; code < 400 || code >= 500 {
			t.Errorf("%s: status %d, want 4xx", path, code)
		}
	}
}

// The player tells a seat that ended from a stream that ended: the first
// forgets the pass, the second only starts again.
func TestWatchPartyGuestPlaybackProblems(t *testing.T) {
	h, service := partyGuestTestHandler(t)
	for _, test := range []struct {
		err  *handlers.PlaybackOperationError
		want ProblemType
	}{
		{&handlers.PlaybackOperationError{Status: 410, Code: "watch_party_guest_ended", Message: "ended", Reason: "removed"}, TypeWatchPartyGuestEnded},
		{&handlers.PlaybackOperationError{Status: 410, Code: "playback_session_ended", Message: "ended", Reason: "watch_party"}, TypePlaybackSessionEnded},
		{&handlers.PlaybackOperationError{Status: 409, Code: "watch_party_guest_not_ready", Message: "not ready"}, TypeWatchPartyGuestNotReady},
		{&handlers.PlaybackOperationError{Status: 503, Code: "dependency_unavailable", Message: "unavailable"}, TypeDependencyUnavailable},
	} {
		service.err = test.err
		requireProblem(t, do(t, h, http.MethodPost, Prefix+"/watch-party-guest/playback/start", playbackJSON(t, partyGuestStartBody(t)), bearer(partyGuestTestPass)), test.want)
	}
}
