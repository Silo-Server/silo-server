package jellycompat

import (
	"net/http"
	"testing"

	"github.com/Silo-Server/silo-server/internal/models"
)

// Where the route streams, a HEAD carries the headers its GET sends, so a
// client or cache that checks an image with HEAD is told what the GET says:
// the same Cache-Control, ETag and Content-Type.
func TestImageRouteHeadMatchesGet(t *testing.T) {
	poster := catalogKey("poster", "original", "a")
	movie := &models.MediaItem{ContentID: "movie-1", Type: "movie", PosterPath: poster}

	for _, tc := range []struct {
		name  string
		query func(f *routeFixture) string
	}{
		{name: "exact tag", query: func(f *routeFixture) string { return tagQuery(f.tag("movie-1", "Primary", poster)) }},
		{name: "no tag", query: func(*routeFixture) string { return "" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRouteFixture(true)
			routeID := f.withItem(movie)
			get := f.do(routeRequest{routeID: routeID, imageType: "Primary", query: tc.query(f)})
			head := f.do(routeRequest{method: http.MethodHead, routeID: routeID, imageType: "Primary", query: tc.query(f)})
			if get.Code != http.StatusOK || head.Code != http.StatusOK {
				t.Fatalf("GET %d, HEAD %d, want 200 for both", get.Code, head.Code)
			}
			for _, field := range []string{"Cache-Control", "ETag", "Content-Type", "Content-Length"} {
				if g, h := get.Header().Get(field), head.Header().Get(field); g != h {
					t.Errorf("%s: GET %q, HEAD %q", field, g, h)
				}
			}
		})
	}

	t.Run("a fallback original is revalidated", func(t *testing.T) {
		f, original, routeID, tag := boxSetRoute(true, "w300", "w500")
		head := f.do(routeRequest{method: http.MethodHead, routeID: routeID, imageType: "Primary", query: tagQuery(tag)})
		if head.Code != http.StatusOK {
			t.Fatalf("HEAD status = %d, want 200 for %s", head.Code, original)
		}
		if got := head.Header().Get("Cache-Control"); got != routeNoCache {
			t.Errorf("Cache-Control = %q, want %q", got, routeNoCache)
		}
	})
}
