package channellogo

import (
	"net/http"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// A service of ProgramImageKind serves a program's image as logos are
// served, from its own route, at its own sizes and bounds: a full HD still
// is taken and stored at 320, 640 and 1280, 640 by default. A logo URL is not
// one of its URLs, nor the reverse, though the secret is the same.
func TestAProgramImageIsServedAtItsKindsSizes(t *testing.T) {
	host := newLogoHost(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(pngOf(t, 1920, 1080))
	})
	images := newHarnessWith(t, func(c *Config) { c.Kind = ProgramImageKind })
	images.candidates.set("program-1", Candidate{Address: livetv.NewSecret(host.URL + "/still.png"), Origin: OriginGuide, SourceID: "guide"})
	u := images.urlOf("program-1")
	if !strings.HasPrefix(u, ProgramImageRoute+"program-1/") {
		t.Fatalf("URL %q; want it under %s", u, ProgramImageRoute)
	}
	rec, err := images.get(u, "", nil)
	if err != nil {
		t.Fatalf("serve: %v", err)
	}
	if w, h := edge(t, rec.Body.Bytes()); w != 640 || h != 360 {
		t.Errorf("default variant %dx%d; want 640x360", w, h)
	}
	rec, err = images.get(u, "2000", nil)
	if err != nil {
		t.Fatal(err)
	}
	if w, _ := edge(t, rec.Body.Bytes()); w != 1280 {
		t.Errorf("largest variant %d wide; want 1280", w)
	}

	logos := newHarness(t)
	logos.candidates.set("program-1", playlistLogo(host.URL+"/still.png"))
	logoURL := logos.urlOf("program-1")
	if _, err := images.get(strings.Replace(logoURL, Route, ProgramImageRoute, 1), "", nil); err == nil {
		t.Error("an image service served a URL a logo service signed")
	}
	if _, err := logos.get(strings.Replace(u, ProgramImageRoute, Route, 1), "", nil); err == nil {
		t.Error("a logo service served a URL an image service signed")
	}
}
