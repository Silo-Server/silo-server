package channellogo

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"testing"
)

// pixels is the web's test image (channelLogo.palette.test.ts): 4x4, count
// pixels of art, the rest clear, or ground when given.
func pixels(art [3]uint8, count int, ground *[3]uint8) []uint8 {
	out := make([]uint8, 16*4)
	for i := range 16 {
		c, a := art, uint8(255)
		if i >= count {
			if ground != nil {
				c = *ground
			} else {
				c, a = [3]uint8{}, 0
			}
		}
		copy(out[i*4:], []uint8{c[0], c[1], c[2], a})
	}
	return out
}

// The server judges a logo's plate by the web's rule (toneOf in
// web/src/lib/tv/channelLogo.ts), on the web's own cases.
func TestTheServerJudgesAPlateAsTheWebDoes(t *testing.T) {
	white := [3]uint8{255, 255, 255}
	for _, tc := range []struct {
		name string
		px   []uint8
		want string
	}{
		{"dark art on clear ground", pixels([3]uint8{20, 20, 24}, 8, nil), ToneDark},
		{"light art on clear ground", pixels([3]uint8{250, 250, 250}, 8, nil), ToneLight},
		{"mid-grey art", pixels([3]uint8{128, 128, 128}, 8, nil), ""},
		{"a logo with its own ground", pixels([3]uint8{20, 20, 24}, 8, &white), ""},
		{"nothing opaque", make([]uint8, 64), ""},
	} {
		if got := toneOfPixels(tc.px); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}

// A rendered logo is sampled as the web samples a loaded one, stretched to
// 16 by 16: light lettering on a clear ground is light.
func TestARenderedLogoHasThePlateOfItsArt(t *testing.T) {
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
	if got := toneOfImage(buf.Bytes()); got != ToneLight {
		t.Errorf("light lettering on a clear ground: %q", got)
	}
}
