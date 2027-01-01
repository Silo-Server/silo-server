package apiv2

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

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
