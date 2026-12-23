package debugserver

import (
	"net/http/httptest"
	"strings"
	"testing"
)

func TestAccessAndFiniteRoutes(t *testing.T) {
	h := newHandler(Config{}, "test-instance")
	for _, tc := range []struct {
		method, path, host, origin, site string
		status                           int
	}{
		{"GET", "/debug/pprof/", "127.0.0.1:6060", "", "", 200},
		{"GET", "/debug/pprof/", "[::1]:9999", "", "", 200},
		{"GET", "/debug/pprof/", "127.0.0.1:9000", "http://127.0.0.1:9000", "same-origin", 200},
		{"POST", "/debug/pprof/heap", "127.0.0.1:6060", "", "", 405},
		{"HEAD", "/debug/pprof/heap", "127.0.0.1:6060", "", "", 405},
		{"GET", "/debug/pprof/", "attacker.example:6060", "", "", 403},
		{"GET", "/debug/pprof/", "localhost:6060", "", "", 403},
		{"GET", "/debug/pprof/", "127.0.0.1:6060", "https://attacker.example", "", 403},
		{"GET", "/debug/pprof/", "127.0.0.1:6060", "null", "", 403},
		{"GET", "/debug/pprof/", "127.0.0.1:6060", "", "cross-site", 403},
		{"GET", "/debug/pprof/cmdline", "127.0.0.1:6060", "", "", 404},
		{"GET", "/debug/pprof/goroutineleak", "127.0.0.1:6060", "", "", 404},
		{"GET", "/debug/pprof/heap/extra", "127.0.0.1:6060", "", "", 404},
		{"GET", "/debug/vars", "127.0.0.1:6060", "", "", 404},
		{"GET", "/debug/pprof/block", "127.0.0.1:6060", "", "", 409},
		{"GET", "/debug/pprof/mutex", "127.0.0.1:6060", "", "", 409},
	} {
		t.Run(tc.method+tc.path+tc.host+tc.origin+tc.site, func(t *testing.T) {
			r := httptest.NewRequest(tc.method, "http://127.0.0.1:6060"+tc.path, nil)
			r.Host = tc.host
			if tc.origin != "" {
				r.Header.Set("Origin", tc.origin)
			}
			if tc.site != "" {
				r.Header.Set("Sec-Fetch-Site", tc.site)
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != tc.status {
				t.Fatalf("status %d, want %d: %s", w.Code, tc.status, w.Body.String())
			}
			if w.Header().Get("Cache-Control") != "no-store" {
				t.Fatal("missing no-store")
			}
			if tc.path == "/debug/pprof/" && tc.status == 200 && (strings.Contains(w.Body.String(), "cmdline") || strings.Contains(w.Body.String(), "href=\"/debug/pprof/block")) {
				t.Fatal("index advertises unsupported or disabled endpoint")
			}
		})
	}
}
