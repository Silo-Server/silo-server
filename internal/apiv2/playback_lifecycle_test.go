package apiv2

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"os"
	"testing"

	"github.com/Silo-Server/silo-server/internal/activitylog"
	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/opslog"
	"github.com/Silo-Server/silo-server/internal/playback"
)

type playbackLogCapture[T any] []T

func (w *playbackLogCapture[T]) Write(entry T) { *w = append(*w, entry) }
func (*playbackLogCapture[T]) Close() error    { return nil }

func TestPlaybackSessionLogCorrelation(t *testing.T) {
	const session = "55555555-5555-4555-8555-555555555555"
	deps := parityDeps(false)
	service := &fixturePlaybackService{}
	// A terminal replan succeeds without echoing the session ID.
	service.response = playback.NewTerminalResponseV3("capacity_unavailable", "busy", true)
	deps.Playback = service
	router := newTestHandler(t, deps)
	progress := func(position int) string {
		return playbackJSON(t, map[string]any{"installation_id": playbackTestInstallation, "sequence": 42, "position": position, "is_paused": false})
	}
	stop := playbackJSON(t, map[string]any{"installation_id": playbackTestInstallation, "stop_id": "44444444-4444-4444-8444-444444444444"})
	for _, tc := range []struct {
		name, method, suffix, body string
		status                     int
		want                       string
		audit                      bool
	}{
		{"progress", http.MethodPost, "/progress", progress(120), 200, session, true},
		{"replan", http.MethodPost, "/replan", playbackJSON(t, playbackReplanFixture(t)), 200, session, true},
		{"stop", http.MethodDelete, "", stop, 200, session, true},
		{"conflict", http.MethodPost, "/progress", progress(121), 409, "", true},
		{"without_audit", http.MethodPost, "/progress", progress(120), 200, session, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var app playbackLogCapture[opslog.Entry]
			prev := slog.Default()
			slog.SetDefault(slog.New(opslog.NewHandler(slog.DiscardHandler, &app, slog.LevelInfo, "test")))
			t.Cleanup(func() { slog.SetDefault(prev) })
			var audit playbackLogCapture[activitylog.LogEntry]
			h := router
			if tc.audit {
				h = activitylog.NewMiddleware(&audit, "test")(h)
			}
			// The listener assigns the ID before Audit receives the request.
			rec := do(t, apimw.RequestID(h), tc.method, Prefix+"/playback/"+session+tc.suffix, tc.body, viewerHeaders())
			if rec.Code != tc.status {
				t.Fatalf("status %d, want %d: %s", rec.Code, tc.status, rec.Body.String())
			}
			requestID := requestIDHeader(rec)
			if requestID == "" {
				t.Fatal("missing X-Request-ID")
			}
			if len(app) != 1 {
				t.Fatalf("application entries = %d, want 1", len(app))
			}
			if got := app[0].RequestID; got != requestID {
				t.Errorf("application request ID = %q, want %q", got, requestID)
			}
			if got := app[0].PlaybackSessionID; got != tc.want {
				t.Errorf("application playback session = %q, want %q", got, tc.want)
			}
			if !tc.audit {
				return
			}
			if len(audit) != 1 {
				t.Fatalf("audit entries = %d, want 1", len(audit))
			}
			if got := audit[0].RequestID; got != requestID {
				t.Errorf("audit request ID = %q, want %q", got, requestID)
			}
			if got := audit[0]; got.PlaybackSessionID != tc.want || got.SessionID != "s1" {
				t.Errorf("audit playback/login sessions = %q/%q, want %q/s1", got.PlaybackSessionID, got.SessionID, tc.want)
			}
		})
	}
}

func playbackReplanFixture(t *testing.T) map[string]any {
	t.Helper()
	data, err := os.ReadFile("../playback/testdata/protocol_v3/start_request.json")
	if err != nil {
		t.Fatal(err)
	}
	var start map[string]any
	if err := json.Unmarshal(data, &start); err != nil {
		t.Fatal(err)
	}
	return map[string]any{
		"installation_id":         playbackTestInstallation,
		"protocol_version":        3,
		"operation":               "seek_reanchor",
		"playback_attempt_id":     "attempt-0123456789",
		"replan_request_id":       "replan-0123456789",
		"failed_plan_id":          "plan-0123456789",
		"plan_attempt_id":         "plan-attempt-0123",
		"plan_attempt_key":        "v3:0123456789abcdef",
		"attempted_plan_keys":     []string{},
		"attempt_count":           1,
		"quality_preference":      "auto",
		"position_seconds":        120.5,
		"metered":                 false,
		"selected_tracks":         map[string]any{},
		"client_capabilities":     start["client_capabilities"],
		"client_playback_context": start["client_playback_context"],
	}
}

func playbackReplanFixtureCases() []fixtureCase {
	var start map[string]any
	fixturePlaybackRead("start_request.json", &start)
	replan := map[string]any{
		"installation_id": playbackTestInstallation, "protocol_version": 3, "operation": "seek_reanchor",
		"playback_attempt_id": "attempt-0123456789", "replan_request_id": "replan-0123456789", "failed_plan_id": "plan-0123456789",
		"plan_attempt_id": "plan-attempt-0123", "plan_attempt_key": "v3:0123456789abcdef", "attempted_plan_keys": []string{}, "attempt_count": 1,
		"quality_preference": "auto", "position_seconds": 120.5, "metered": false, "selected_tracks": map[string]any{},
		"client_capabilities": start["client_capabilities"], "client_playback_context": start["client_playback_context"],
	}
	session := "11111111-1111-4111-8111-111111111111"
	return []fixtureCase{
		{name: "playback_replan_reanchored", operationID: "replanPlayback", method: http.MethodPost, path: Prefix + "/playback/" + session + "/replan", body: fixturePlaybackJSON(replan), schema: "#/components/schemas/PlaybackDecision", scenario: "A seek re-anchor answers a whole replacement plan with opaque identifiers; track, quality and output changes use the same operation.", status: 200, headers: viewerHeaders(), assertHeaders: []string{"Content-Type", "Cache-Control"}},
	}
}
