package apiv2

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/overlays"
)

// Embedding the service keeps the fake focused on the read boundary.
type overlayImageBytes struct {
	OverlayImageService
	ref string
}

func (s overlayImageBytes) Get(_ context.Context, ref string) ([]byte, error) {
	if ref != s.ref {
		return nil, overlays.ErrImageNotFound
	}
	return []byte("image"), nil
}

// A TV client draws overlay images to a canvas from a page on another origin.
func TestOverlayImageAnswersCrossOrigin(t *testing.T) {
	ref := strings.Repeat("a", 64) + ".webp"
	h := NewHandler(Dependencies{OverlayImages: overlayImageBytes{ref: ref}})
	u := Prefix + "/overlay-images/" + ref
	for name, tc := range map[string]struct {
		method, url string
		headers     map[string]string
		want        int
	}{
		"bytes":        {http.MethodGet, u, nil, http.StatusOK},
		"head":         {http.MethodHead, u, nil, http.StatusOK},
		"not modified": {http.MethodGet, u, map[string]string{"If-None-Match": `"` + ref + `"`}, http.StatusNotModified},
		"unknown":      {http.MethodGet, Prefix + "/overlay-images/" + strings.Repeat("b", 64) + ".webp", nil, http.StatusNotFound},
	} {
		t.Run(name, func(t *testing.T) {
			got := do(t, h, tc.method, tc.url, "", with(tc.headers, "Origin", "null"))
			if got.Code != tc.want {
				t.Fatalf("status = %d, want %d", got.Code, tc.want)
			}
			requireImageCORS(t, got)
		})
	}
}
