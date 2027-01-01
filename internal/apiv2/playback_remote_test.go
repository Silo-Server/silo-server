package apiv2

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/playback/remote"
	"github.com/Silo-Server/silo-server/internal/tv"
)

type remoteFixture struct{ actor remote.Actor }

func (f *remoteFixture) Available(context.Context, remote.Actor) (bool, error) { return true, nil }
func (f *remoteFixture) Sync(_ context.Context, a remote.Actor, req remote.SyncRequest) (remote.Snapshot, error) {
	f.actor = a
	device := remote.RemoteDevice{ID: playbackTestInstallation, Name: req.Name, Platform: req.Platform}
	if req.Channel != nil {
		device.Channels, device.ChannelName, device.ChannelNumber = true, req.Channel.Name, req.Channel.Number
		device.RemotePlayback = remote.RemotePlayback{SessionID: req.SessionID, ChannelID: req.ChannelID}
	}
	return remote.Snapshot{SelfID: playbackTestInstallation, Revision: 1, ServerMS: 1800000000000, Devices: []remote.RemoteDevice{device}, Groups: []remote.RemoteGroup{}, Commands: []remote.RemoteCommand{}, Operations: []remote.RemoteOperation{}}, nil
}
func (f *remoteFixture) Operate(ctx context.Context, a remote.Actor, req remote.OperationRequest) (remote.Snapshot, error) {
	if req.SessionID == "stale" {
		return remote.Snapshot{}, remote.ErrConflict
	}
	s, _ := f.Sync(ctx, a, remote.SyncRequest{Name: "Office", Platform: "tvos"})
	s.Operations = []remote.RemoteOperation{{ID: req.ID, Action: req.Action, Status: "pending"}}
	return s, nil
}
func (f *remoteFixture) Respond(context.Context, remote.Actor, remote.ResponseRequest) (remote.Snapshot, error) {
	return remote.Snapshot{}, remote.ErrNotFound
}

func TestPlaybackRemoteRequiresAnEligibleLogin(t *testing.T) {
	deps, _ := catalogDeps(t)
	deps.Playback = &fakePlaybackService{}
	path := Prefix + "/playback/remote/sync"
	body := `{"name":"Office","platform":"tvos"}`
	h := newTestHandler(t, deps)
	requireProblem(t, do(t, h, http.MethodPost, path, body, viewerHeaders()), TypeCapabilityDisabled)
	fake := &remoteFixture{}
	deps.PlaybackRemote = fake
	h = newTestHandler(t, deps)
	grant := with(bearer(grantedAppToken), "X-Profile-Id", "p-owner")
	for _, headers := range []map[string]string{viewerHeaders(), grant} {
		response := do(t, h, http.MethodGet, Prefix+"/playback/capabilities", "", headers)
		if response.Code != 200 || strings.Contains(response.Body.String(), "remote_devices_v1") != (headers["Authorization"] == viewerHeaders()["Authorization"]) {
			t.Fatalf("capabilities %d %s", response.Code, response.Body)
		}
	}
	denied := do(t, h, http.MethodPost, path, body, grant)
	if denied.Code != 403 || fake.actor.LoginID != "" {
		t.Fatalf("granted app got through: %d %s", denied.Code, denied.Body)
	}
	ok := do(t, h, http.MethodPost, path, body, viewerHeaders())
	if ok.Code != 200 || fake.actor.LoginID == "" || fake.actor.ProfileID != "p-owner" || strings.Contains(ok.Body.String(), fake.actor.LoginID) || !strings.Contains(ok.Body.String(), `"commands":[]`) {
		t.Fatalf("roster: %d %s", ok.Code, ok.Body)
	}
	requireProblem(t, do(t, h, http.MethodPost, Prefix+"/playback/remote/operations", `{"id":"22222222-2222-4222-8222-222222222222","action":"move","session_id":"stale"}`, viewerHeaders()), TypeConflict)
}

// wireRemoteChannel turns TV on with one channel the profile sees and one that
// exists outside its projection.
func wireRemoteChannel(deps *Dependencies) {
	on := tv.DefaultSettings()
	on.Enabled = true
	deps.TV = fakeTV{settings: on}
	deps.TVViewer = &fakeTVViewer{channels: []tv.VisibleChannel{{Channel: tv.Channel{ID: "ch-5", Name: "News", Number: "5"}}}, withheld: []string{"ch-late"}}
}

func TestPlaybackRemoteChannelsFollowTheProfile(t *testing.T) {
	deps, _ := catalogDeps(t)
	deps.Playback, deps.PlaybackRemote = &fakePlaybackService{}, &remoteFixture{}
	wireRemoteChannel(&deps)
	allowed := deps.TV.(fakeTV)
	refused := allowed
	refused.profile = func(access.Scope) tv.ProfileCapability { return tv.ProfileCapability{} }
	off := fakeTV{settings: tv.DefaultSettings()}
	sync := func(channel string) (string, string) {
		return Prefix + "/playback/remote/sync", `{"name":"Office","platform":"tvos","features":["channels"],"session_id":"44444444-4444-4444-8444-444444444444","channel_id":"` + channel + `"}`
	}
	launch := func(channel string) (string, string) {
		return Prefix + "/playback/remote/operations", `{"id":"22222222-2222-4222-8222-222222222222","action":"launch","target_ids":["` + playbackTestInstallation + `"],"channel_id":"` + channel + `"}`
	}
	for _, test := range []struct {
		name    string
		tv      fakeTV
		offered bool
		found   bool
	}{{"allowed", allowed, true, true}, {"a profile without channels", refused, false, true}, {"TV turned off", off, false, false}} {
		deps.TV = test.tv
		h := newTestHandler(t, deps)
		capabilities := do(t, h, http.MethodGet, Prefix+"/playback/capabilities", "", viewerHeaders()).Body.String()
		if strings.Contains(capabilities, `"remote_channels_v1"`) != test.offered || !strings.Contains(capabilities, `"remote_devices_v1"`) {
			t.Errorf("%s: %s", test.name, capabilities)
		}
		for _, request := range []func(string) (string, string){sync, launch} {
			path, body := request("ch-late")
			requireProblem(t, do(t, h, http.MethodPost, path, body, viewerHeaders()), TypeNotFound)
			path, body = request("ch-5")
			if got := do(t, h, http.MethodPost, path, body, viewerHeaders()); (got.Code == http.StatusOK) != test.found {
				t.Errorf("%s: %s answered %d %s", test.name, path, got.Code, got.Body)
			}
		}
	}
}
