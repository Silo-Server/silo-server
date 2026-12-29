package channellogo

import (
	"bytes"
	"image"

	_ "golang.org/x/image/webp" // the variants the renderer makes
)

// The plate a logo with a clear ground is set on: light art on a dark plate
// and dark art on a light one. The server judges it when it renders a logo,
// as the web judged it from the pixels of one it had loaded, so a logo the
// browser cannot read pixels of (an image of another origin, a stored one's
// storage URL) gets its plate all the same.
const (
	ToneLight = "light"
	ToneDark  = "dark"
)

// toneSample is the edge of the square a logo is stretched to before its
// pixels are judged, as the web's canvas is.
const toneSample = 16

// toneOfImage judges the plate of an encoded image, "" for none or when it
// does not decode.
func toneOfImage(data []byte) string {
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return ""
	}
	return toneOfPixels(sample(img))
}

// sample stretches img to toneSample by toneSample, each pixel the mean of
// the source pixels it covers, colors weighted by their alpha, as RGBA bytes
// whose colors are not premultiplied (a canvas's getImageData).
func sample(img image.Image) []uint8 {
	b := img.Bounds()
	out := make([]uint8, toneSample*toneSample*4)
	if b.Empty() {
		return out
	}
	for cy := range toneSample {
		y0, y1 := b.Min.Y+cy*b.Dy()/toneSample, b.Min.Y+(cy+1)*b.Dy()/toneSample
		y1 = max(y1, y0+1)
		for cx := range toneSample {
			x0, x1 := b.Min.X+cx*b.Dx()/toneSample, b.Min.X+(cx+1)*b.Dx()/toneSample
			x1 = max(x1, x0+1)
			var r, g, bl, a, n uint64
			for y := y0; y < y1 && y < b.Max.Y; y++ {
				for x := x0; x < x1 && x < b.Max.X; x++ {
					// RGBA is premultiplied, 16 bits a channel.
					pr, pg, pb, pa := img.At(x, y).RGBA()
					r, g, bl, a, n = r+uint64(pr), g+uint64(pg), bl+uint64(pb), a+uint64(pa), n+1
				}
			}
			i := (cy*toneSample + cx) * 4
			if n == 0 || a == 0 {
				continue
			}
			out[i] = uint8(r * 255 / a)    //nolint:gosec // at most 255: a premultiplied channel never exceeds its alpha
			out[i+1] = uint8(g * 255 / a)  //nolint:gosec // as above
			out[i+2] = uint8(bl * 255 / a) //nolint:gosec // as above
			out[i+3] = uint8(a / n >> 8)   //nolint:gosec // a 16-bit mean, shifted to 8
		}
	}
	return out
}

// toneOfPixels is the web's rule (toneOf, web/src/lib/tv/channelLogo.ts) on
// RGBA bytes: a logo with no transparency (fewer than one pixel in twenty
// mostly clear) brings its own ground and has no plate; otherwise the mean
// relative luminance of its opaque pixels, each counted by its alpha, says
// light at 0.6 or more and dark at 0.45 or less, and nothing between.
func toneOfPixels(px []uint8) string {
	var weight, light float64
	clearPixels := 0
	count := len(px) / 4
	for i := 0; i+3 < len(px); i += 4 {
		alpha := float64(px[i+3]) / 255
		if alpha < 0.5 {
			clearPixels++
		}
		if alpha == 0 {
			continue
		}
		luminance := (0.2126*float64(px[i]) + 0.7152*float64(px[i+1]) + 0.0722*float64(px[i+2])) / 255
		light += luminance * alpha
		weight += alpha
	}
	if weight == 0 || float64(clearPixels) < float64(count)*0.05 {
		return ""
	}
	switch mean := light / weight; {
	case mean >= 0.6:
		return ToneLight
	case mean <= 0.45:
		return ToneDark
	}
	return ""
}
