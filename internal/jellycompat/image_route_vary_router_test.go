package jellycompat

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/config"
)

// varyFields is the set of header names the Vary values of a response name,
// lower-cased.
func varyFields(header http.Header) map[string]bool {
	fields := map[string]bool{}
	for _, value := range header.Values("Vary") {
		for _, field := range strings.Split(value, ",") {
			if field = strings.ToLower(strings.TrimSpace(field)); field != "" {
				fields[field] = true
			}
		}
	}
	return fields
}

// The router's CORS middleware names Origin in Vary before the image route
// runs, because it answers a cross-origin request differently. The route adds
// the headers that decide whether a session sees an image and must keep that
// field, or a shared cache serves one origin's answer to another.
func TestImageRouteKeepsCORSVary(t *testing.T) {
	cfg, err := config.LoadFromDB(map[string]string{})
	if err != nil {
		t.Fatalf("LoadFromDB: %v", err)
	}
	for _, mode := range routeModes {
		t.Run(mode.name, func(t *testing.T) {
			router := NewRouter(Dependencies{Config: cfg, StreamStoredArtwork: mode.stream})
			req := httptest.NewRequest(http.MethodGet, "/Items/no-such-item/Images/Primary", nil)
			req.Header.Set("Origin", "https://app.example")
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)

			if rec.Code != http.StatusNotFound {
				t.Fatalf("status = %d, want 404; body = %q", rec.Code, rec.Body.String())
			}
			got := varyFields(rec.Header())
			want := []string{"origin", "authorization", "x-emby-authorization", "x-emby-token", "x-mediabrowser-token"}
			if !mode.stream {
				want = append(want, "user-agent")
			}
			for _, field := range want {
				if !got[field] {
					t.Errorf("Vary = %q, want it to name %q", rec.Header().Values("Vary"), field)
				}
			}
			if mode.stream && got["user-agent"] {
				t.Errorf("Vary = %q, want no User-Agent where the route streams", rec.Header().Values("Vary"))
			}
		})
	}
}
