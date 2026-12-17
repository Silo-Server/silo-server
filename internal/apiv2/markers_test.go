package apiv2

import (
	"context"
	"net/http"
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	catalogpkg "github.com/Silo-Server/silo-server/internal/catalog"
)

type fakeMarkers struct {
	calls   int
	target  handlers.MarkerTarget
	changes handlers.MarkerChanges
	resets  [][]string
	err     error
}

func (f *fakeMarkers) GetMarkers(_ context.Context, _ catalogpkg.AccessFilter, target handlers.MarkerTarget) (handlers.FileMarkersView, error) {
	f.calls++
	f.target = target
	return handlers.FileMarkersView{FileID: 5, Intro: handlers.MarkerSegmentView{Start: new(0.0), End: new(12.0)}}, f.err
}
func (f *fakeMarkers) SetMarkers(ctx context.Context, access catalogpkg.AccessFilter, target handlers.MarkerTarget, changes handlers.MarkerChanges) (handlers.FileMarkersView, error) {
	f.changes = changes
	return f.GetMarkers(ctx, access, target)
}
func (f *fakeMarkers) ClearMarker(ctx context.Context, access catalogpkg.AccessFilter, id int, segment string) (handlers.FileMarkersView, error) {
	return f.SetMarkers(ctx, access, handlers.MarkerTarget{FileID: id}, handlers.MarkerChanges{segment: nil})
}

func (f *fakeMarkers) ResetMarkers(ctx context.Context, access catalogpkg.AccessFilter, id int, segments []string) (handlers.FileMarkersView, error) {
	f.resets = append(f.resets, segments)
	return f.GetMarkers(ctx, access, handlers.MarkerTarget{FileID: id})
}

func markerFixtureCases() []fixtureCase {
	var cases []fixtureCase
	for _, spec := range []struct{ name, id, method, path, body string }{
		{"get_file_markers_ok", "getFileMarkers", http.MethodGet, "/api/v2/markers/files/5", ""},
		{"get_item_markers_ok", "getItemMarkers", http.MethodGet, "/api/v2/markers/items/movie:one", ""},
		{"set_file_markers_ok", "setFileMarkers", http.MethodPut, "/api/v2/markers/files/5", `{"intro":{"end_seconds":12},"credits":null}`},
		{"set_item_markers_ok", "setItemMarkers", http.MethodPut, "/api/v2/markers/items/movie:one", `{"recap":null}`},
		{"clear_file_marker_segment_ok", "clearFileMarkerSegment", http.MethodDelete, "/api/v2/markers/files/5/intro", ""},
	} {
		cases = append(cases, fixtureCase{name: spec.name, operationID: spec.id, method: spec.method, path: spec.path, body: spec.body, headers: bearer(adminToken), status: http.StatusOK, schema: "#/components/schemas/FileMarkers", assertHeaders: []string{"Content-Type", "Cache-Control"}, scenario: "Synthetic marker projection; supplied segments update or clear while omitted segments remain unchanged."})
	}
	return append(cases, fixtureCase{name: "set_file_markers_permission_denied", operationID: "setFileMarkers", method: http.MethodPut, path: "/api/v2/markers/files/5", body: `{}`, headers: bearer(memberToken), status: http.StatusForbidden, schema: "#/components/schemas/Problem", assertHeaders: []string{"Content-Type", "Cache-Control"}, scenario: "An account without marker-edit permission cannot mutate marker state."})
}

// markerResetFixtureCases cover resetting manual markers to automatic.
func markerResetFixtureCases() []fixtureCase {
	return []fixtureCase{
		{name: "reset_file_markers_ok", operationID: "resetFileMarkers", method: http.MethodPost, path: "/api/v2/markers/files/5/reset", body: `{"segments":["intro","credits"]}`, headers: bearer(adminToken), status: http.StatusOK, schema: "#/components/schemas/FileMarkers", assertHeaders: []string{"Content-Type", "Cache-Control"}, scenario: "Synthetic marker projection; the selected kinds lose their manual markers and deletions, and the response is the file's markers right after the reset."},
		{name: "reset_file_markers_permission_denied", operationID: "resetFileMarkers", method: http.MethodPost, path: "/api/v2/markers/files/5/reset", headers: bearer(memberToken), status: http.StatusForbidden, schema: "#/components/schemas/Problem", assertHeaders: []string{"Content-Type", "Cache-Control"}, scenario: "An account without marker-edit permission cannot reset markers to automatic."},
		{name: "marker_capabilities", operationID: "getMarkerCapabilities", method: http.MethodGet, path: "/api/v2/markers/capabilities", headers: bearer(adminToken), status: http.StatusOK, schema: "#/components/schemas/MarkerCapabilities", assertHeaders: []string{"Content-Type", "Cache-Control"}, scenario: "Marker capabilities report that manual marker kinds can be reset to automatic."},
	}
}

// A reset names the kinds to hand back to automatic sources; an absent body
// resets every kind.
func TestResetFileMarkersForwardsSegments(t *testing.T) {
	deps, _ := catalogDeps(t)
	markers := &fakeMarkers{}
	deps.Markers = markers
	h := newTestHandler(t, deps)
	for _, tc := range []struct {
		name, body string
		status     int
		want       []string
	}{
		{"named kinds", `{"segments":["credits"]}`, http.StatusOK, []string{"credits"}},
		{"absent body", "", http.StatusOK, nil},
		{"unknown kind", `{"segments":["opening"]}`, http.StatusUnprocessableEntity, nil},
		{"object kind", `{"segments":[{}]}`, http.StatusUnprocessableEntity, nil},
		{"null kinds", `{"segments":null}`, http.StatusUnprocessableEntity, nil},
		{"null body", `null`, http.StatusUnprocessableEntity, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			markers.resets = nil
			rec := do(t, h, http.MethodPost, "/api/v2/markers/files/5/reset", tc.body, bearer(adminToken))
			if rec.Code != tc.status {
				t.Fatalf("status %d %s, want %d", rec.Code, rec.Body.String(), tc.status)
			}
			if tc.status != http.StatusOK {
				if len(markers.resets) != 0 {
					t.Fatalf("rejected reset reached the service: %v", markers.resets)
				}
				return
			}
			if len(markers.resets) != 1 || !slices.Equal(markers.resets[0], tc.want) {
				t.Fatalf("resets = %v, want one of %v", markers.resets, tc.want)
			}
		})
	}
}
