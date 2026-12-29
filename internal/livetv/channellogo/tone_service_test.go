//go:build !silo_node

package channellogo

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"path/filepath"
	"testing"
)

// lightLogo is light lettering on a clear ground: a logo for a dark plate.
func lightLogo(t *testing.T) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, 120, 40))
	for y := 10; y < 30; y++ {
		for x := 10; x < 110; x++ {
			img.Set(x, y, color.NRGBA{R: 245, G: 245, B: 240, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func lightLogoHost(t *testing.T) *logoHost {
	t.Helper()
	logo := lightLogo(t)
	return newLogoHost(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(logo) })
}

// A list read gives a stored logo's plate with its URL, so a client that
// cannot read the logo's pixels draws it on the right one; a logo not
// stored yet has none, and the client judges it itself.
func TestAListReadCarriesAStoredLogosPlate(t *testing.T) {
	host := lightLogoHost(t)
	h := newHarness(t)
	h.candidates.set("ch", playlistLogo(host.URL+"/l/light.png"))
	urls, tones := h.svc.Logos(context.Background(), []string{"ch"})
	if urls["ch"] == "" || tones["ch"] != "" {
		t.Fatalf("before the logo is stored: %q, plate %q", urls["ch"], tones["ch"])
	}
	if rec, err := h.get(urls["ch"], "", nil); err != nil || rec.Code != http.StatusOK {
		t.Fatal(err)
	}
	if _, tones := h.svc.Logos(context.Background(), []string{"ch"}); tones["ch"] != ToneLight {
		t.Errorf("a stored light logo's plate: %q", tones["ch"])
	}
}

// The plate survives a restart: it is judged again from the stored logo.
func TestAStoredLogosPlateSurvivesARestart(t *testing.T) {
	host := lightLogoHost(t)
	dir := filepath.Join(t.TempDir(), "logos")
	first := newHarnessWith(t, func(cfg *Config) { cfg.Dir = dir })
	first.candidates.set("ch", playlistLogo(host.URL+"/l/light.png"))
	if rec, err := first.get(first.urlOf("ch"), "", nil); err != nil || rec.Code != http.StatusOK {
		t.Fatal(err)
	}
	_ = first.svc.Close()
	second := newHarnessWith(t, func(cfg *Config) { cfg.Dir = dir })
	second.candidates.set("ch", playlistLogo(host.URL+"/l/light.png"))
	if _, tones := second.svc.Logos(context.Background(), []string{"ch"}); tones["ch"] != ToneLight {
		t.Errorf("after a restart: %q", tones["ch"])
	}
}

// With a shared store, every server gives the plate recorded with the
// stored logo.
func TestEveryServerGivesTheStoredPlate(t *testing.T) {
	host := lightLogoHost(t)
	d := newDeployment()
	a, b := d.server(t, nil), d.server(t, nil)
	storeOne(t, d, a, host.URL+"/l/light.png")
	b.candidates.set("ch", playlistLogo(host.URL+"/l/light.png"))
	if _, tones := b.svc.Logos(context.Background(), []string{"ch"}); tones["ch"] != ToneLight {
		t.Errorf("server b's plate: %q", tones["ch"])
	}
}
