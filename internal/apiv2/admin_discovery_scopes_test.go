package apiv2

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/nodemetrics"
	"github.com/Silo-Server/silo-server/internal/nodepool"
	mediarequests "github.com/Silo-Server/silo-server/internal/requests"
)

type fixedResourceSampler nodemetrics.Snapshot

func (s fixedResourceSampler) Fresh(context.Context) nodemetrics.Snapshot {
	return nodemetrics.Snapshot(s)
}

// A monitoring key reads the same operations as an administrator, minus the
// deployment layout (mount paths, raw preparation failures, and node
// addresses, overrides and health-blob extras) and the power to force
// aggregate refreshes.
func TestMonitorScopeWithholdsDeploymentDetails(t *testing.T) {
	deps := pilotDeps(nil, nil)
	deps.AdminResourceSampler = fixedResourceSampler{Available: true, System: &nodemetrics.SystemStats{Cores: 4, Disks: []nodemetrics.DiskStats{{Path: "/srv/secret-media", Role: "library-0", TotalGB: 10}}},
		Attribution: &nodemetrics.ResourceAttribution{Process: &nodemetrics.ProcessStats{CPUPct: new(12.5)}, Children: &nodemetrics.ChildStats{Workload: "ffmpeg", CPUPct: new(0.0)}}}
	deps.AdminDownloadPreparations = new(fakeAdminDownloadPreparations)
	insights := new(dashboardInsightsStub)
	deps.AdminDashboardInsights = insights
	deps.AdminNodesRead = &adminNodesReadStub{nodes: []*nodepool.Node{{
		ID: 3, Name: "gpu-01", Type: "transcode", URL: "http://10.0.0.9:8090", Healthy: true, CreatedAt: time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC), DownloadArtifactDirOverride: new("/srv/secret-artifacts"),
		LastStats: json.RawMessage(`{"system":{"cores":8,"disks":[{"path":"/srv/secret-scratch","role":"scratch","total_gb":5}]},"build":{"revision":"secret-build"},"artifacts":{"dir":"/srv/secret-artifacts"}}`),
	}}}
	requests := fixtureAdminRequests()
	requests.failed = true
	deps.AdminRequests = monitoredRequestQueue{requests}
	users := map[int]*models.User{1: {ID: 1, Role: "user", Enabled: true}, 2: {ID: 2, Role: "admin", Enabled: true}}
	deps.Auth = apimw.NewAuthMiddleware(fakeTokens{}, fakeSessions{}, fakeAPIKeys{keys: map[string]*models.APIKey{
		"sa_monitor":        {ID: 1, UserID: 2, Scopes: []string{auth.ScopeAdminMonitorRead}},
		"sa_member_monitor": {ID: 2, UserID: 1, Scopes: []string{auth.ScopeAdminMonitorRead}},
		"sa_admin":          {ID: 3, UserID: 2},
	}}, fakeUsers{users: users})
	h := NewHandler(deps)

	for _, path := range []string{"/admin/system/resources", "/admin/downloads/preparations", "/admin/nodes/summary", "/admin/requests", "/admin/requests/r-1/events", "/admin/requests/counts"} {
		rec := do(t, h, "GET", Prefix+path, "", bearer("sa_monitor"))
		if rec.Code != 200 || strings.Contains(rec.Body.String(), "secret") {
			t.Fatal(path, rec.Code, rec.Body.String())
		}
		requireProblem(t, do(t, h, "GET", Prefix+path, "", bearer("sa_member_monitor")), TypePermissionDenied)
	}
	// A monitor charts Silo's own CPU beside the host's from these two reads.
	if body := do(t, h, "GET", Prefix+"/admin/system/resources", "", bearer("sa_monitor")).Body.String(); !strings.Contains(body, `"process":{"cpu_pct":12.5}`) || !strings.Contains(body, `"cpu_pct":0}`) {
		t.Fatal("monitor resources lost the CPU shares", body)
	}
	if rec := do(t, h, "GET", Prefix+"/admin/system/resources/capabilities", "", bearer("sa_monitor")); rec.Code != 200 || !strings.Contains(rec.Body.String(), `"process_cpu_percent":true`) {
		t.Fatal("monitor capabilities", rec.Code, rec.Body.String())
	}
	rec := do(t, h, "GET", Prefix+"/admin/nodes/summary", "", bearer("sa_monitor"))
	if !strings.Contains(rec.Body.String(), `"cores":8`) || !strings.Contains(rec.Body.String(), `"role":"scratch"`) {
		t.Fatal("node summary lost its resource sample", rec.Body.String())
	}
	requireProblem(t, do(t, h, "GET", Prefix+"/admin/nodes", "", bearer("sa_monitor")), TypePermissionDenied)
	// Request failures stay out, and the configuration that names servers
	// and routing rules is refused outright.
	if body := do(t, h, "GET", Prefix+"/admin/requests", "", bearer("sa_monitor")).Body.String(); strings.Contains(body, "last_error") || strings.Contains(body, "radarr.lan") || strings.Contains(body, "instance_name") || strings.Contains(body, "route_name") || !strings.Contains(body, `"id":"r-1"`) {
		t.Fatal("monitor request list", body)
	}
	// The counts carry the requests switch, so the key needs no settings read.
	if body := do(t, h, "GET", Prefix+"/admin/requests/counts", "", bearer("sa_monitor")).Body.String(); !strings.Contains(body, `"requests_enabled":true`) {
		t.Fatal("monitor request counts", body)
	}
	for _, path := range []string{"/admin/request-integrations", "/admin/request-settings", "/admin/request-routes"} {
		requireProblem(t, do(t, h, "GET", Prefix+path, "", bearer("sa_monitor")), TypePermissionDenied)
	}

	// A scoped key reads cached aggregates; it cannot force the queries.
	if rec := do(t, h, "GET", Prefix+"/admin/stats/top-activity?refresh=true", "", bearer("sa_monitor")); rec.Code != 200 || insights.refresh {
		t.Fatal("monitor key refreshed the aggregate", rec.Code, rec.Body.String())
	}
	if rec := do(t, h, "GET", Prefix+"/admin/stats/top-activity?refresh=true", "", bearer("sa_admin")); rec.Code != 200 || !insights.refresh {
		t.Fatal("administrator refresh ignored", rec.Code, rec.Body.String())
	}

	// Unscoped administrators keep the full documents.
	for path, want := range map[string]string{"/admin/system/resources": "/srv/secret-media", "/admin/downloads/preparations": "No space left", "/admin/nodes": "/srv/secret-artifacts", "/admin/requests": "radarr.lan", "/admin/requests/r-1/events": "secret-router"} {
		if rec := do(t, h, "GET", Prefix+path, "", bearer("sa_admin")); rec.Code != 200 || !strings.Contains(rec.Body.String(), want) {
			t.Fatal(path, rec.Code, rec.Body.String())
		}
	}
}

// File paths on the catalog listing need an unscoped caller or the
// admin:catalog:paths scope. The monitoring scope, which promises no paths,
// is refused rather than answered without them, so a mirror never mistakes
// the gap for missing files.
func TestCatalogPathsScopeGatesListingFilePaths(t *testing.T) {
	deps := pilotDeps(nil, nil)
	listing := new(fakeAdminCatalogItems)
	deps.AdminCatalogItems = listing
	users := map[int]*models.User{1: {ID: 1, Role: "user", Enabled: true}, 2: {ID: 2, Role: "admin", Enabled: true}}
	deps.Auth = apimw.NewAuthMiddleware(fakeTokens{}, fakeSessions{}, fakeAPIKeys{keys: map[string]*models.APIKey{
		"sa_monitor":      {ID: 1, UserID: 2, Scopes: []string{auth.ScopeAdminMonitorRead}},
		"sa_paths":        {ID: 2, UserID: 2, Scopes: []string{auth.ScopeAdminCatalogPaths}},
		"sa_both":         {ID: 3, UserID: 2, Scopes: []string{auth.ScopeAdminMonitorRead, auth.ScopeAdminCatalogPaths}},
		"sa_admin":        {ID: 4, UserID: 2},
		"sa_member_paths": {ID: 5, UserID: 1, Scopes: []string{auth.ScopeAdminCatalogPaths}},
	}}, fakeUsers{users: users})
	h := NewHandler(deps)
	const items, withPaths, path = Prefix + "/admin/catalog/items", Prefix + "/admin/catalog/items?include_file_paths=true", "/media/tv/Breaking Bad/Season 01/S01E02.mkv"

	for key, allowed := range map[string]bool{"sa_monitor": false, "sa_paths": true, "sa_both": true, "sa_admin": true} {
		rec := do(t, h, "GET", Prefix+"/admin/catalog/capabilities", "", bearer(key))
		var caps AdminCatalogCapabilities
		if err := json.Unmarshal(rec.Body.Bytes(), &caps); err != nil || rec.Code != 200 || caps.ItemFilePaths != allowed {
			t.Fatal(key, rec.Code, rec.Body.String(), err)
		}
		if rec := do(t, h, "GET", items, "", bearer(key)); rec.Code != 200 || strings.Contains(rec.Body.String(), "file_path") {
			t.Fatal(key, "listing without the flag", rec.Code, rec.Body.String())
		}
		if !allowed {
			calls := listing.calls
			requireProblem(t, do(t, h, "GET", withPaths, "", bearer(key)), TypePermissionDenied)
			if listing.calls != calls {
				t.Fatal(key, "denied request reached the listing")
			}
			continue
		}
		if rec := do(t, h, "GET", withPaths, "", bearer(key)); rec.Code != 200 || !strings.Contains(rec.Body.String(), path) {
			t.Fatal(key, "listing with the flag", rec.Code, rec.Body.String())
		}
	}
	requireProblem(t, do(t, h, "GET", withPaths, "", bearer("sa_member_paths")), TypePermissionDenied)
	requireProblem(t, do(t, h, "GET", Prefix+"/admin/sessions", "", bearer("sa_paths")), TypePermissionDenied)
}

// monitoredRequestQueue adds the admin queue reads to the request fixture.
// Its one event carries the kind of text a failed submission leaves.
type monitoredRequestQueue struct{ *fakeAdminRequests }

func (monitoredRequestQueue) CountAdminViews(context.Context, mediarequests.Viewer) (mediarequests.AdminViewCounts, error) {
	return mediarequests.AdminViewCounts{Failed: 1}, nil
}

func (monitoredRequestQueue) ListRequestEvents(context.Context, mediarequests.Viewer, string) ([]mediarequests.RequestEvent, error) {
	return []mediarequests.RequestEvent{{ID: 1, RequestID: "r-1", EventType: "outcome_failed", Message: "http://secret-router:7878 refused the connection", CreatedAt: fixedTime()}}, nil
}

// A monitoring key reads who is watching live TV as it reads library
// playback: the running streams, their history, the period's totals and how
// channels play. What an administrator called a source stays out, as a
// request's download server does. Stopping a stream takes the control scope.
func TestMonitorKeyReadsLiveTV(t *testing.T) {
	streams := new(stoppableStreams)
	deps := fixtureDeps()
	deps.AdminTVStreams, deps.AdminTVLiveHistory = streams, new(periodHistory)
	deps.AdminTVPerformance = &fakePerformance{channels: []livetv.ChannelPerformance{{ChannelID: "ch-1", Name: "News", SourceName: "secret-provider"}}}
	users := map[int]*models.User{1: {ID: 1, Role: "user", Enabled: true}, 2: {ID: 2, Role: "admin", Enabled: true}}
	deps.Auth = apimw.NewAuthMiddleware(fakeTokens{}, fakeSessions{}, fakeAPIKeys{keys: map[string]*models.APIKey{
		"sa_monitor":        {ID: 1, UserID: 2, Scopes: []string{auth.ScopeAdminMonitorRead}},
		"sa_member_monitor": {ID: 2, UserID: 1, Scopes: []string{auth.ScopeAdminMonitorRead}},
		"sa_control":        {ID: 3, UserID: 2, Scopes: []string{auth.ScopeAdminSessionsControl}},
		"sa_admin":          {ID: 4, UserID: 2},
	}}, fakeUsers{users: users})
	h := NewHandler(deps)

	for path, want := range map[string]string{
		"/streams": `"viewers":[`, "/live/history": `"items":[`, "/live/insights": `"watched_seconds":`, "/live/performance": `"channel_name":"News"`,
	} {
		rec := do(t, h, "GET", adminTV+path, "", bearer("sa_monitor"))
		if rec.Code != 200 || !strings.Contains(rec.Body.String(), want) || strings.Contains(rec.Body.String(), "secret") {
			t.Errorf("%s for a monitoring key: %d %s", path, rec.Code, rec.Body.String())
		}
		requireProblem(t, do(t, h, "GET", adminTV+path, "", bearer("sa_member_monitor")), TypePermissionDenied)
	}
	for key, budget := range map[string]string{"sa_monitor": `"scratch_budget_bytes":0`, "sa_admin": `"scratch_budget_bytes":4096`} {
		body := do(t, h, "GET", adminTV+"/streams", "", bearer(key)).Body.String()
		if !strings.Contains(body, budget) || !strings.Contains(body, `"channel_name":"News"`) || !strings.Contains(body, `"client_name":"Player"`) {
			t.Errorf("the streams for %s: %s", key, body)
		}
	}
	if rec := do(t, h, "GET", adminTV+"/live/performance", "", bearer("sa_admin")); !strings.Contains(rec.Body.String(), "secret-provider") {
		t.Error("an unscoped key lost the source's name", rec.Code, rec.Body.String())
	}
	for path, want := range map[string]string{"/admin/sessions/capabilities": `"live_tv":true`, "/admin/insights/capabilities": `"live_tv":true`} {
		if rec := do(t, h, "GET", Prefix+path, "", bearer("sa_monitor")); rec.Code != 200 || !strings.Contains(rec.Body.String(), want) {
			t.Errorf("%s does not say live TV is served: %d %s", path, rec.Code, rec.Body.String())
		}
	}

	const stop = adminTV + "/streams/in-1/stop"
	requireProblem(t, do(t, h, "POST", stop, "", bearer("sa_monitor")), TypePermissionDenied)
	if rec := do(t, h, "POST", stop, "", bearer("sa_control")); rec.Code != 204 || len(streams.stopped) != 1 {
		t.Errorf("stop with the control scope: %d %s, stopped %v", rec.Code, rec.Body.String(), streams.stopped)
	}
}
