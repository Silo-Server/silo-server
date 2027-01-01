package apiv2

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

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

func histogramSampleCount(t *testing.T, vec *prometheus.HistogramVec, labels prometheus.Labels) uint64 {
	t.Helper()
	obs, err := vec.GetMetricWith(labels)
	if err != nil {
		t.Fatalf("labels %v: %v", labels, err)
	}
	metric, ok := obs.(prometheus.Metric)
	if !ok {
		t.Fatalf("observer %T does not implement prometheus.Metric", obs)
	}
	var m dto.Metric
	if err := metric.Write(&m); err != nil {
		t.Fatalf("write metric: %v", err)
	}
	return m.GetHistogram().GetSampleCount()
}

func TestSyncRemotePlaybackIsUntimedWhileMutationsAreTimed(t *testing.T) {
	deps, _ := catalogDeps(t)
	deps.Playback = &fakePlaybackService{}
	deps.PlaybackRemote = &remoteFixture{}
	h := newTestHandler(t, deps)

	syncCountLabels := prometheus.Labels{
		labelAPIMajor:    "2",
		labelOperationID: "syncRemotePlayback",
		labelMethod:      http.MethodPost,
		labelStatusClass: "2xx",
		labelErrorCode:   labelNone,
		labelAuthClass:   "session",
		labelClient:      labelNone,
	}
	syncDurLabels := prometheus.Labels{
		labelAPIMajor:    "2",
		labelOperationID: "syncRemotePlayback",
		labelMethod:      http.MethodPost,
	}
	beforeSyncCount := counterValue(t, requestsTotal, syncCountLabels)
	beforeSyncDur := histogramSampleCount(t, requestDuration, syncDurLabels)

	rec := do(t, h, http.MethodPost, Prefix+"/playback/remote/sync", `{"name":"Office","platform":"tvos"}`, viewerHeaders())
	if rec.Code != http.StatusOK {
		t.Fatalf("sync status = %d; body %s", rec.Code, rec.Body.String())
	}
	if got := counterValue(t, requestsTotal, syncCountLabels) - beforeSyncCount; got != 1 {
		t.Fatalf("sync requests_total delta = %v, want 1", got)
	}
	if got := histogramSampleCount(t, requestDuration, syncDurLabels) - beforeSyncDur; got != 0 {
		t.Fatalf("sync request_duration sample count delta = %d, want 0", got)
	}

	opDurLabels := prometheus.Labels{
		labelAPIMajor:    "2",
		labelOperationID: "requestRemotePlayback",
		labelMethod:      http.MethodPost,
	}
	beforeOpDur := histogramSampleCount(t, requestDuration, opDurLabels)
	rec = do(t, h, http.MethodPost, Prefix+"/playback/remote/operations", `{"id":"22222222-2222-4222-8222-222222222222","action":"move","session_id":"live"}`, viewerHeaders())
	if rec.Code != http.StatusOK {
		t.Fatalf("operations status = %d; body %s", rec.Code, rec.Body.String())
	}
	if got := histogramSampleCount(t, requestDuration, opDurLabels) - beforeOpDur; got != 1 {
		t.Fatalf("operations request_duration sample count delta = %d, want 1", got)
	}
}

func TestPlaybackRemoteDemoMemoizationAndCapabilities(t *testing.T) {
	deps, _ := catalogDeps(t)
	deps.Playback = &fakePlaybackService{}
	deps.PlaybackRemote = &remoteFixture{}

	// flakySettings succeeds once and fails every subsequent read, so a 200
	// proves demoGate memoized its decision for remoteViewer within the request.
	deps.DemoSettings = &flakySettings{value: "false"}
	h := newTestHandler(t, deps)
	rec := do(t, h, http.MethodPost, Prefix+"/playback/remote/sync", `{"name":"Office","platform":"tvos"}`, viewerHeaders())
	if rec.Code != http.StatusOK {
		t.Fatalf("memoized sync status = %d; body %s", rec.Code, rec.Body.String())
	}

	// GET /api/v2/playback/capabilities bypasses demoGate, so remoteViewer must
	// still enforce demoAllows when demo mode is on or unreadable.
	for _, tc := range []struct {
		name     string
		settings fakeSettings
	}{
		{"demo on hides remote", fakeSettings{demo: true}},
		{"settings error hides remote", fakeSettings{err: errors.New("settings unavailable")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deps.DemoSettings = tc.settings
			h := newTestHandler(t, deps)
			rec := do(t, h, http.MethodGet, Prefix+"/playback/capabilities", "", viewerHeaders())
			if rec.Code != http.StatusOK {
				t.Fatalf("capabilities status = %d; body %s", rec.Code, rec.Body.String())
			}
			if strings.Contains(rec.Body.String(), "remote_devices_v1") {
				t.Fatalf("capabilities advertised remote_devices_v1 unexpectedly: %s", rec.Body.String())
			}
		})
	}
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
