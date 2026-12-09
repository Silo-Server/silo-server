//go:build !silo_node

package imageutil

import (
	"bytes"
	"encoding/binary"
	"hash/crc32"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"math"
	"slices"
	"testing"

	"github.com/h2non/bimg"
	_ "golang.org/x/image/webp"
)

// largeTestJPEG encodes a width×height gradient so the bytes are a real,
// decodable JPEG of meaningful dimensions rather than a fixture file.
func largeTestJPEG(t testing.TB, width, height int) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, width, height))
	for y := 0; y < height; y++ {
		for x := 0; x < width; x++ {
			img.SetNRGBA(x, y, color.NRGBA{
				R: uint8(x * 255 / width),
				G: uint8(y * 255 / height),
				B: uint8((x + y) * 255 / (width + height)),
				A: 255,
			})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 85}); err != nil {
		t.Fatalf("encode test jpeg: %v", err)
	}
	return buf.Bytes()
}

func testPNG(t *testing.T, width, height int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	for y := 0; y < height; y++ {
		for x := 0; x < width; x++ {
			img.Set(x, y, color.RGBA{R: uint8(x), G: uint8(y), B: 99, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	return buf.Bytes()
}

// withPNGDimensions rewrites the IHDR width and height of a PNG, keeping the
// chunk CRC valid, so a small file declares an arbitrarily large raster.
func withPNGDimensions(t *testing.T, data []byte, width, height uint32) []byte {
	t.Helper()
	out := bytes.Clone(data)
	// Signature (8) + length (4) + "IHDR" (4), then width, height.
	const ihdr = 8 + 4
	if string(out[ihdr:ihdr+4]) != "IHDR" {
		t.Fatal("IHDR is not the first chunk")
	}
	binary.BigEndian.PutUint32(out[ihdr+4:], width)
	binary.BigEndian.PutUint32(out[ihdr+8:], height)
	binary.BigEndian.PutUint32(out[ihdr+4+13:], crc32.ChecksumIEEE(out[ihdr:ihdr+4+13]))
	return out
}

// TMDB serves logos as SVGs whose canvas is a few dozen units wide. Drawn at
// that canvas, every rung of a logo was a 54px image. The size asked for is
// small enough for any node's decode budget, so the result does not depend on
// the test machine's memory.
func TestRasterizeWithinDrawsSVGAtTheRequestedSize(t *testing.T) {
	const maxDim = 1000
	cases := map[string]struct {
		svg                 string
		wantWidth, wantHigh int
	}{
		"viewBox only": {
			svg:       `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 53.921 24"><rect width="53.921" height="24" fill="#f64312"/></svg>`,
			wantWidth: maxDim, wantHigh: 445,
		},
		// The declared size rounds to 1x1; the raster must still be maxDim.
		"fractional canvas": {
			svg:       `<svg xmlns="http://www.w3.org/2000/svg" width="1.49" height="1.49"><rect width="1.49" height="1.49"/></svg>`,
			wantWidth: maxDim, wantHigh: maxDim,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			rasterized, err := RasterizeWithin([]byte(tc.svg), maxDim)
			if err != nil {
				t.Fatalf("RasterizeWithin: %v", err)
			}
			size, err := bimg.NewImage(rasterized).Size()
			if err != nil {
				t.Fatalf("Size: %v", err)
			}
			// libvips rounds each edge, so allow a pixel either way.
			if abs(size.Width-tc.wantWidth) > 1 || abs(size.Height-tc.wantHigh) > 1 {
				t.Fatalf("rasterized to %dx%d, want %dx%d", size.Width, size.Height, tc.wantWidth, tc.wantHigh)
			}
		})
	}
}

func abs(n int) int {
	if n < 0 {
		return -n
	}
	return n
}

// withJPEGSegment inserts an APPn segment with payload after a JPEG's SOI.
func withJPEGSegment(t *testing.T, jpg []byte, marker byte, payload []byte) []byte {
	t.Helper()
	if len(jpg) < 2 || jpg[0] != 0xff || jpg[1] != 0xd8 {
		t.Fatal("not a JPEG")
	}
	segment := binary.BigEndian.AppendUint16([]byte{0xff, marker}, uint16(len(payload)+2))
	return slices.Concat(jpg[:2], segment, payload, jpg[2:])
}

// adobeRGBProfile is an ICC v2 matrix/TRC profile with Adobe RGB (1998)'s
// D50-adapted primaries and gamma, so a test can tag an image as Adobe RGB
// without a profile file.
func adobeRGBProfile() []byte {
	fixed := func(v float64) []byte { return binary.BigEndian.AppendUint32(nil, uint32(int32(math.Round(v*65536)))) }
	xyz := func(x, y, z float64) []byte {
		return slices.Concat([]byte("XYZ \x00\x00\x00\x00"), fixed(x), fixed(y), fixed(z))
	}
	trc := []byte("curv\x00\x00\x00\x00\x00\x00\x00\x01\x02\x33\x00\x00") // gamma 563/256, padded
	tags := []struct {
		sig  string
		data []byte
	}{
		{"wtpt", xyz(0.9642, 1, 0.8249)},
		{"rXYZ", xyz(0.6097, 0.3111, 0.0195)},
		{"gXYZ", xyz(0.2053, 0.6257, 0.0609)},
		{"bXYZ", xyz(0.1492, 0.0632, 0.7446)},
		{"rTRC", trc}, {"gTRC", trc}, {"bTRC", trc},
	}
	header := make([]byte, 128)
	copy(header[8:], "\x02\x10\x00\x00mntrRGB XYZ ")
	copy(header[36:], "acsp")
	copy(header[68:], slices.Concat(fixed(0.9642), fixed(1), fixed(0.8249)))
	table := binary.BigEndian.AppendUint32(nil, uint32(len(tags)))
	var body []byte
	offset := 128 + 4 + 12*len(tags)
	for _, tag := range tags {
		table = append(table, tag.sig...)
		table = binary.BigEndian.AppendUint32(table, uint32(offset+len(body)))
		table = binary.BigEndian.AppendUint32(table, uint32(len(tag.data)))
		body = append(body, tag.data...)
	}
	profile := slices.Concat(header, table, body)
	binary.BigEndian.PutUint32(profile, uint32(len(profile)))
	return profile
}

// Encodes strip the embedded profile, so a source tagged Adobe RGB has to be
// converted to sRGB first. Read as sRGB, its 40,180,70 looks washed out.
func TestEncodesConvertEmbeddedProfilesToSRGB(t *testing.T) {
	img := image.NewNRGBA(image.Rect(0, 0, 64, 64))
	for i := 0; i < len(img.Pix); i += 4 {
		copy(img.Pix[i:], []byte{40, 180, 70, 255})
	}
	var raw bytes.Buffer
	if err := jpeg.Encode(&raw, img, &jpeg.Options{Quality: 100}); err != nil {
		t.Fatal(err)
	}
	src := withJPEGSegment(t, raw.Bytes(), 0xe2, append([]byte("ICC_PROFILE\x00\x01\x01"), adobeRGBProfile()...))
	want := [3]int{0, 181, 58} // Adobe RGB 40,180,70 in sRGB

	for name, encode := range map[string]func() ([]byte, error){
		"EncodePNGWithin": func() ([]byte, error) { out, _, _, err := EncodePNGWithin(src, 64, 64); return out, err },
		"GenerateVariants": func() ([]byte, error) {
			result, err := GenerateVariants(src, []int{300})
			if err != nil {
				return nil, err
			}
			return result.Variants[0].Data, nil
		},
	} {
		out, err := encode()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		decoded, _, err := image.Decode(bytes.NewReader(out))
		if err != nil {
			t.Fatalf("%s: decode: %v", name, err)
		}
		r, g, b, _ := decoded.At(32, 32).RGBA()
		got := [3]int{int(r >> 8), int(g >> 8), int(b >> 8)}
		// Lossy WebP moves a saturated color by up to about a dozen levels;
		// unconverted, red stays near 40.
		for i := range got {
			if abs(got[i]-want[i]) > 16 {
				t.Fatalf("%s: pixel = %v, want about %v", name, got, want)
			}
		}
	}
}

// exifOrientation6 is an APP1 payload whose only tag is EXIF orientation 6,
// a quarter turn clockwise.
var exifOrientation6 = []byte("Exif\x00\x00II*\x00\x08\x00\x00\x00\x01\x00\x12\x01\x03\x00\x01\x00\x00\x00\x06\x00\x00\x00\x00\x00\x00\x00")

// The bounds apply to the image as drawn: a 1600x1200 JPEG with EXIF
// orientation 6 is drawn 1200x1600.
func TestEncodeWithinBoundsTheRotatedImage(t *testing.T) {
	src := withJPEGSegment(t, largeTestJPEG(t, 1600, 1200), 0xe1, exifOrientation6)
	_, width, height, err := EncodeWebPWithin(src, 1000, 1000)
	if err != nil {
		t.Fatal(err)
	}
	if width != 750 || height != 1000 {
		t.Fatalf("encoded %dx%d, want 750x1000", width, height)
	}
}

// animatedTestWebP wraps a still lossy WebP's bitstream in a two-frame
// animation.
func animatedTestWebP(t *testing.T, width, height int) []byte {
	t.Helper()
	still, err := bimg.NewImage(testPNG(t, width, height)).Process(bimg.Options{Type: bimg.WEBP, Quality: 50, StripMetadata: true})
	if err != nil {
		t.Fatal(err)
	}
	le24 := func(v int) []byte { return []byte{byte(v), byte(v >> 8), byte(v >> 16)} }
	chunk := func(fourCC string, payload ...[]byte) []byte {
		body := slices.Concat(payload...)
		out := binary.LittleEndian.AppendUint32([]byte(fourCC), uint32(len(body)))
		out = append(out, body...)
		if len(body)%2 == 1 {
			out = append(out, 0)
		}
		return out
	}
	frame := chunk("ANMF", le24(0), le24(0), le24(width-1), le24(height-1), le24(100), []byte{0}, still[12:])
	body := slices.Concat([]byte("WEBP"),
		chunk("VP8X", []byte{0x02, 0, 0, 0}, le24(width-1), le24(height-1)),
		chunk("ANIM", []byte{0, 0, 0, 0, 0, 0}),
		frame, frame)
	return slices.Concat(binary.LittleEndian.AppendUint32([]byte("RIFF"), uint32(len(body))), body)
}

// An upload that fits is kept only when it is still and fits as drawn: an
// animated WebP, or a JPEG that fits only before its EXIF quarter turn, is
// re-encoded to a still WebP within the bounds.
func TestKeepOrEncodeWebPWithinReencodesAnimatedAndRotated(t *testing.T) {
	for _, tc := range []struct {
		name          string
		data          []byte
		width, height int
	}{
		{"animated WebP", animatedTestWebP(t, 64, 36), 64, 36},
		{"JPEG drawn 1080x1920", withJPEGSegment(t, largeTestJPEG(t, 1920, 1080), 0xe1, exifOrientation6), 608, 1080},
	} {
		out, mediaType, err := KeepOrEncodeWebPWithin(tc.data, 1920, 1080)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		size, err := bimg.NewImage(out).Size()
		if err != nil || bytes.Equal(out, tc.data) || mediaType != "image/webp" || animatedWebP(out) ||
			size.Width != tc.width || size.Height != tc.height {
			t.Fatalf("%s: kept = %v, %s %dx%d animated = %v (%v), want a still %dx%d image/webp re-encode",
				tc.name, bytes.Equal(out, tc.data), mediaType, size.Width, size.Height, animatedWebP(out), err, tc.width, tc.height)
		}
	}
}
