package apiv2

import (
	"encoding/json"
	"net/http"
	"os"
	"testing"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
)

// deviceCases are the device a request declares: another of the person's
// devices, one the app made up, and none.
var deviceCases = []struct {
	name    string
	headers map[string]string
}{
	{"another device's id", map[string]string{"X-Silo-Device-Id": "living-room-tv", "X-Silo-Device-Name": "Living room", "X-Silo-Device-Platform": "tvOS", "X-Device-ID": "living-room-tv"}},
	{"an invented id", map[string]string{"X-Silo-Device-Id": "app-made-up", "X-Device-ID": "app-made-up"}},
	{"no id", map[string]string{}},
}

// requestHeaders is a session's request acting as p-owner with the case's
// device headers.
func requestHeaders(token string, device map[string]string) map[string]string {
	h := with(bearer(token), "X-Profile-Id", "p-owner")
	for k, v := range device {
		h[k] = v
	}
	return h
}

// TestGrantedAppDeclaresNoDeviceToPlayback: a session another app's key
// opened cannot tell the server which of the person's devices it is, so
// whatever it declares, a playback start records no device in the profile's
// device registry, and start, replan and route events key no connection
// record, under another device's id, an invented one, or none. A password
// session and a device signed in by code still declare theirs. Catches the
// gate's strip of the declared device going missing, which let the app
// rename another device's registry entry or clear its learned limit.
func TestGrantedAppDeclaresNoDeviceToPlayback(t *testing.T) {
	deps, _ := catalogDeps(t)
	fake := &fakePlaybackService{}
	data, err := os.ReadFile("../playback/testdata/protocol_v3/decision_response.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &fake.response); err != nil {
		t.Fatal(err)
	}
	deps.Playback = fake
	h := newTestHandler(t, deps)
	event := map[string]any{"installation_id": playbackTestInstallation, "event_id": playbackTestEvent, "protocol_version": 3, "playback_attempt_id": "attempt-0123456789", "session_id": "11111111-1111-4111-8111-111111111111", "event": "first_frame", "diagnostics": map[string]string{"decoder_name": "synthetic"}}
	routes := []struct{ name, path, body string }{
		{"start", "/playback/start", playbackJSON(t, playbackStartFixture(t))},
		{"replan", "/playback/11111111-1111-4111-8111-111111111111/replan", playbackJSON(t, playbackReplanFixture(t))},
		{"route event", "/playback/route-events", playbackJSON(t, event)},
	}
	for _, route := range routes {
		for _, device := range deviceCases {
			for _, token := range []string{grantedAppToken, memberToken, deviceLoginToken} {
				t.Run(route.name+"/"+device.name+"/"+token, func(t *testing.T) {
					fake.caller = handlers.PlaybackCaller{}
					rec := do(t, h, http.MethodPost, Prefix+route.path, route.body, requestHeaders(token, device.headers))
					if rec.Code < 200 || rec.Code > 299 {
						t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
					}
					got := fake.caller
					want := device.headers["X-Silo-Device-Id"]
					if token == grantedAppToken {
						want = ""
					}
					if got.ConnectionDeviceID != want || got.DeviceID != device.headers["X-Device-ID"] && token != grantedAppToken || token == grantedAppToken && got.DeviceID != "" {
						t.Fatalf("connection device %q, playback device %q", got.ConnectionDeviceID, got.DeviceID)
					}
					if route.name == "start" && got.DeclaredDevice.DeviceID != want {
						t.Fatalf("registry device %q, want %q", got.DeclaredDevice.DeviceID, want)
					}
				})
			}
		}
	}
}
