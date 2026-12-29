package apiv2

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/playback/remote"
)

type remoteFixture struct{ actor remote.Actor }

func (f *remoteFixture) Available(context.Context, remote.Actor) (bool, error) { return true, nil }
func (f *remoteFixture) Sync(_ context.Context, a remote.Actor, req remote.SyncRequest) (remote.Snapshot, error) {
	f.actor = a
	return remote.Snapshot{SelfID: playbackTestInstallation, Revision: 1, ServerMS: 1800000000000, Devices: []remote.RemoteDevice{{ID: playbackTestInstallation, Name: req.Name, Platform: req.Platform}}, Groups: []remote.RemoteGroup{}, Commands: []remote.RemoteCommand{}, Operations: []remote.RemoteOperation{}}, nil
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
