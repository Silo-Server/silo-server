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

	cases := []struct {
		name          string
		opID          string
		path          string
		body          string
		headers       map[string]string
		wantStatus    int
		wantClass     string
		wantErr       string
		wantAuthClass string
		wantClient    string
		wantTimed     uint64
	}{
		{
			name:          "sync long poll is untimed",
			opID:          "syncRemotePlayback",
			path:          Prefix + "/playback/remote/sync",
			body:          `{"name":"Office","platform":"tvos"}`,
			headers:       viewerHeaders(),
			wantStatus:    http.StatusOK,
			wantClass:     "2xx",
			wantErr:       labelNone,
			wantAuthClass: "session",
			wantClient:    labelNone,
			wantTimed:     0,
		},
		{
			name:          "refused sync stays untimed",
			opID:          "syncRemotePlayback",
			path:          Prefix + "/playback/remote/sync",
			body:          `{"name":"Office","platform":"tvos"}`,
			headers:       with(bearer(grantedAppToken), "X-Profile-Id", "p-owner"),
			wantStatus:    http.StatusForbidden,
			wantClass:     "4xx",
			wantErr:       TypePermissionDenied.ID,
			wantAuthClass: authClassAnonymous,
			wantClient:    labelOther,
			wantTimed:     0,
		},
		{
			name:          "requestRemotePlayback stays timed",
			opID:          "requestRemotePlayback",
			path:          Prefix + "/playback/remote/operations",
			body:          `{"id":"22222222-2222-4222-8222-222222222222","action":"move","session_id":"live"}`,
			headers:       viewerHeaders(),
			wantStatus:    http.StatusOK,
			wantClass:     "2xx",
			wantErr:       labelNone,
			wantAuthClass: "session",
			wantClient:    labelNone,
			wantTimed:     1,
		},
		{
			name:          "respondRemotePlayback stays timed",
			opID:          "respondRemotePlayback",
			path:          Prefix + "/playback/remote/responses",
			body:          `{"command_id":"22222222-2222-4222-8222-222222222222","result":"ready"}`,
			headers:       viewerHeaders(),
			wantStatus:    http.StatusNotFound,
			wantClass:     "4xx",
			wantErr:       TypeNotFound.ID,
			wantAuthClass: "session",
			wantClient:    labelNone,
			wantTimed:     1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			countLabels := prometheus.Labels{
				labelAPIMajor:    "2",
				labelOperationID: tc.opID,
				labelMethod:      http.MethodPost,
				labelStatusClass: tc.wantClass,
				labelErrorCode:   tc.wantErr,
				labelAuthClass:   tc.wantAuthClass,
				labelClient:      tc.wantClient,
			}
			durLabels := prometheus.Labels{
				labelAPIMajor:    "2",
				labelOperationID: tc.opID,
				labelMethod:      http.MethodPost,
			}
			beforeCount := counterValue(t, requestsTotal, countLabels)
			beforeDur := histogramSampleCount(t, requestDuration, durLabels)

			rec := do(t, h, http.MethodPost, tc.path, tc.body, tc.headers)
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d; body %s", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if got := counterValue(t, requestsTotal, countLabels) - beforeCount; got != 1 {
				t.Fatalf("requests_total delta = %v, want 1", got)
			}
			if got := histogramSampleCount(t, requestDuration, durLabels) - beforeDur; got != tc.wantTimed {
				t.Fatalf("request_duration sample count delta = %d, want %d", got, tc.wantTimed)
			}
		})
	}
}

type countingDemoSettings struct {
	demo  bool
	err   error
	reads int
}

func (c *countingDemoSettings) Get(_ context.Context, key string) (string, error) {
	if key == "demo.enabled" {
		c.reads++
	}
	if c.err != nil {
		return "", c.err
	}
	if key == "demo.enabled" && c.demo {
		return "true", nil
	}
	return "", nil
}

func TestPlaybackRemoteDemoMemoizationAndCapabilities(t *testing.T) {
	deps, _ := catalogDeps(t)
	deps.Playback = &fakePlaybackService{}
	fake := &remoteFixture{}
	deps.PlaybackRemote = fake
	settings := &countingDemoSettings{}
	deps.DemoSettings = settings
	h := newTestHandler(t, deps)

	// Each DemoRestricted remote playback mutation must check demo.enabled once
	// per request (memoized across demoGate and remoteViewer), not twice.
	for _, tc := range []struct {
		name       string
		path       string
		body       string
		wantStatus int
	}{
		{"sync", Prefix + "/playback/remote/sync", `{"name":"Office","platform":"tvos"}`, http.StatusOK},
		{"operations", Prefix + "/playback/remote/operations", `{"id":"22222222-2222-4222-8222-222222222222","action":"move","session_id":"live"}`, http.StatusOK},
		{"responses", Prefix + "/playback/remote/responses", `{"command_id":"22222222-2222-4222-8222-222222222222","result":"ready"}`, http.StatusNotFound},
	} {
		t.Run("mutation_"+tc.name, func(t *testing.T) {
			settings.demo, settings.err, settings.reads = false, nil, 0
			rec := do(t, h, http.MethodPost, tc.path, tc.body, viewerHeaders())
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d; body %s", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if settings.reads != 1 {
				t.Fatalf("demo.enabled reads = %d, want 1", settings.reads)
			}
		})
	}

	// Flipping demo mode on takes effect immediately on the next request (no
	// cross-request TTL) and refuses the mutation in demoGate with one lookup.
	settings.demo, settings.err, settings.reads = true, nil, 0
	fake.actor = remote.Actor{}
	rec := do(t, h, http.MethodPost, Prefix+"/playback/remote/sync", `{"name":"Office","platform":"tvos"}`, viewerHeaders())
	if !isDemoRefusal(rec) || fake.actor.LoginID != "" {
		t.Fatalf("demo mutation = %d %s (actor %+v), want demo refusal", rec.Code, rec.Body.String(), fake.actor)
	}
	if settings.reads != 1 {
		t.Fatalf("demo refusal reads = %d, want 1", settings.reads)
	}

	// A settings lookup failure fails closed with 500 internal_error and one lookup.
	settings.demo, settings.err, settings.reads = false, errors.New("settings unavailable"), 0
	rec = do(t, h, http.MethodPost, Prefix+"/playback/remote/sync", `{"name":"Office","platform":"tvos"}`, viewerHeaders())
	if isDemoRefusal(rec) {
		t.Fatalf("unreadable setting answered as demo refusal: %s", rec.Body.String())
	}
	requireProblem(t, rec, TypeInternalError)
	if settings.reads != 1 {
		t.Fatalf("error path reads = %d, want 1", settings.reads)
	}

	// GET /api/v2/playback/capabilities bypasses demoGate, so remoteViewer must
	// still enforce demoAllows and fail closed when demo mode is on or unreadable.
	for _, tc := range []struct {
		name           string
		demo           bool
		err            error
		wantAdvertised bool
	}{
		{"demo off advertises remote", false, nil, true},
		{"demo on hides remote", true, nil, false},
		{"settings error hides remote", false, errors.New("settings unavailable"), false},
	} {
		t.Run("capabilities_"+tc.name, func(t *testing.T) {
			settings.demo, settings.err, settings.reads = tc.demo, tc.err, 0
			rec := do(t, h, http.MethodGet, Prefix+"/playback/capabilities", "", viewerHeaders())
			if rec.Code != http.StatusOK {
				t.Fatalf("capabilities status = %d; body %s", rec.Code, rec.Body.String())
			}
			advertised := strings.Contains(rec.Body.String(), "remote_devices_v1")
			if advertised != tc.wantAdvertised {
				t.Fatalf("remote_devices_v1 advertised = %v, want %v; body %s", advertised, tc.wantAdvertised, rec.Body.String())
			}
			if settings.reads != 1 {
				t.Fatalf("capabilities demo.enabled reads = %d, want 1", settings.reads)
			}
		})
	}

	// Administrators are never restricted by demo mode and skip the setting read.
	settings.demo, settings.err, settings.reads = true, errors.New("settings unavailable"), 0
	adminHeaders := with(bearer(adminToken), "X-Profile-Id", "p-primary")
	if rec := do(t, h, http.MethodPost, Prefix+"/playback/remote/sync", `{"name":"Office","platform":"tvos"}`, adminHeaders); rec.Code != http.StatusOK {
		t.Fatalf("admin sync = %d %s", rec.Code, rec.Body.String())
	}
	if rec := do(t, h, http.MethodGet, Prefix+"/playback/capabilities", "", adminHeaders); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "remote_devices_v1") {
		t.Fatalf("admin capabilities = %d %s", rec.Code, rec.Body.String())
	}
	if settings.reads != 0 {
		t.Fatalf("admin reads = %d, want 0", settings.reads)
	}
}
