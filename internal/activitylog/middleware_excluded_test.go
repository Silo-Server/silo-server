package activitylog

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// Requests that only a capability in their path authorizes and that come in
// bursts, a live stream's playlists and segments, a guide page's channel logos
// and program images and a screen of posters, are not activity: a flood of
// made-up ones would be a row each.
func TestCapabilityImageAndStreamPathsWriteNoRow(t *testing.T) {
	for path, want := range map[string]int{
		"/api/v2/tv/live/s/grant/master.m3u8":                                        0,
		"/api/v2/tv/channel-logos/ch-1/0123456789abcdef0123456789abcdef?exp=1&sig=s": 0,
		"/api/v2/tv/program-images/p-1/0123456789abcdef0123456789abcdef?exp=1&sig=s": 0,
		"/api/v2/artwork/tmdb/movies/123/poster/w500.rev.webp?exp=1&sig=s":           0,
		"/api/v2/tv/channels": 1,
	} {
		capture := &captureWriter{}
		h := NewMiddleware(capture, "node")(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, path, nil))
		if len(capture.entries) != want {
			t.Errorf("%s: %d rows, want %d", path, len(capture.entries), want)
		}
	}
}
