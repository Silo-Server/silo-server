package httpstream

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// Only body bytes of a successful response are delivery: playback progress is
// judged by it, so a client retrying a failing request must not look like one
// that is playing.
func TestNotifyDeliveryReportsOnlySuccessfulBodies(t *testing.T) {
	for name, tc := range map[string]struct {
		method string
		serve  http.HandlerFunc
		want   int
	}{
		"implicit 200":    {http.MethodGet, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "media") }, 1},
		"partial content": {http.MethodGet, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(206); _, _ = io.WriteString(w, "media") }, 1},
		"read from": {http.MethodGet, func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.(io.ReaderFrom).ReadFrom(strings.NewReader("media"))
		}, 1},
		"early hints first": {http.MethodGet, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(103); _, _ = io.WriteString(w, "media") }, 1},
		"not found":         {http.MethodGet, func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "missing", 404) }, 0},
		"redirect":          {http.MethodGet, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(302); _, _ = io.WriteString(w, "moved") }, 0},
		"empty 200":         {http.MethodGet, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(200) }, 0},
		"head":              {http.MethodHead, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "media") }, 0},
	} {
		t.Run(name, func(t *testing.T) {
			got := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				tc.serve(NotifyDelivery(w, r, func() { got++ }), r)
			}))
			req, err := http.NewRequest(tc.method, server.URL, nil)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := server.Client().Transport.RoundTrip(req)
			if err != nil {
				t.Fatal(err)
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			server.Close() // waits for the handler
			if got != tc.want {
				t.Fatalf("delivery reported %d times, want %d", got, tc.want)
			}
		})
	}
}

// A response that runs for hours keeps reporting, so it does not look stalled
// the moment it ends, but not on every write.
func TestNotifyDeliveryKeepsReportingWhileMediaFlows(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		got := 0
		w := NotifyDelivery(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil), func() { got++ })
		for range 60 {
			if _, err := io.WriteString(w, "media"); err != nil {
				t.Fatal(err)
			}
			time.Sleep(time.Second) //nolint:forbidigo // synctest's fake clock: media flows for a minute
		}
		if got != 6 {
			t.Fatalf("delivery reported %d times in a minute, want 6", got)
		}
	})
}
