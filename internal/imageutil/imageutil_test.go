//go:build !silo_node

package imageutil

import (
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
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
		// Self-contained vector features real SVG exports use stay accepted:
		// plain SVG 1.1 DOCTYPE, Latin-1 declaration, internal #fragment hrefs
		// and CSS url(#...), <feImage href="#...">, and non-CSS apostrophes.
		"vector features": {
			svg: `<?xml version="1.0" encoding="ISO-8859-1"?>` +
				`<!DOCTYPE svg PUBLIC "-//W3C//DTD SVG 1.1//EN" "http://www.w3.org/Graphics/SVG/1.1/DTD/svg11.dtd">` +
				`<svg xmlns="http://www.w3.org/2000/svg" xmlns:xlink="http://www.w3.org/1999/xlink" viewBox="0 0 100 50">` +
				`<metadata><xmpGImg:image xmlns:xmpGImg="http://ns.adobe.com/xap/1.0/g/img/">/9j/4AAQ</xmpGImg:image></metadata>` +
				`<style>.cls { fill: url(#grad); }</style>` +
				`<defs>` +
				`<linearGradient id="grad"><stop offset="0" stop-color="#f64312"/></linearGradient>` +
				`<rect id="box" width="100" height="50" class="cls"/>` +
				`<filter id="f"><feImage href="#box"/></filter>` +
				`</defs>` +
				`<a href="https://example.org"><g data-name="Director's Cut"><use xlink:href="#box" filter="url('#f')"/></g></a>` +
				`</svg>`,
			wantWidth: maxDim, wantHigh: 500,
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

// solid1BitPNG builds a valid, tightly compressed width×height 1-bit grayscale
// PNG without allocating a full RGBA raster, so a >maxSourcePixels bomb is
// only a few kilobytes on the wire.
func solid1BitPNG(t *testing.T, width, height int) []byte {
	t.Helper()
	var out bytes.Buffer
	out.Write([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'})
	writeChunk := func(typ string, payload []byte) {
		var hdr [4]byte
		binary.BigEndian.PutUint32(hdr[:], uint32(len(payload)))
		out.Write(hdr[:])
		out.WriteString(typ)
		out.Write(payload)
		sum := crc32.NewIEEE()
		sum.Write([]byte(typ))
		sum.Write(payload)
		binary.BigEndian.PutUint32(hdr[:], sum.Sum32())
		out.Write(hdr[:])
	}
	ihdr := make([]byte, 13)
	binary.BigEndian.PutUint32(ihdr[0:4], uint32(width))
	binary.BigEndian.PutUint32(ihdr[4:8], uint32(height))
	ihdr[8] = 1 // 1-bit grayscale
	writeChunk("IHDR", ihdr)

	row := make([]byte, 1+(width+7)/8)
	var idat bytes.Buffer
	zw, err := zlib.NewWriterLevel(&idat, zlib.BestCompression)
	if err != nil {
		t.Fatal(err)
	}
	for range height {
		if _, err := zw.Write(row); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	writeChunk("IDAT", idat.Bytes())
	writeChunk("IEND", nil)
	return out.Bytes()
}

// A 1x1 SVG embedding a raster or nested SVG via data: URI, CSS url(),
// XInclude, xml-stylesheet, DTD entity, or gzip compression would bypass the
// decode budget if handed straight to libvips/librsvg. Every vector must be
// refused with ErrInvalidImage before libvips decodes it.
func TestRasterizeWithinRejectsSVGDecodeBombs(t *testing.T) {
	// 10001x10000 exceeds maxSourcePixels (100M) while compressing to ~12 KiB.
	bombB64 := base64.StdEncoding.EncodeToString(solid1BitPNG(t, 10_001, 10_000))
	tinyB64 := base64.StdEncoding.EncodeToString(solid1BitPNG(t, 4, 4))

	nestedImageSVG := base64.StdEncoding.EncodeToString([]byte(fmt.Sprintf(
		`<svg xmlns="http://www.w3.org/2000/svg" width="1" height="1"><image width="1" height="1" href="data:image/png;base64,%s"/></svg>`, tinyB64)))
	nestedPatternSVG := base64.StdEncoding.EncodeToString([]byte(fmt.Sprintf(
		`<svg xmlns="http://www.w3.org/2000/svg"><pattern id="p" width="1" height="1"><image width="1" height="1" href="data:image/png;base64,%s"/></pattern></svg>`, tinyB64)))
	nestedGroupSVG := base64.StdEncoding.EncodeToString([]byte(fmt.Sprintf(
		`<svg xmlns="http://www.w3.org/2000/svg"><g id="g"><image width="1" height="1" href="data:image/png;base64,%s"/></g></svg>`, tinyB64)))

	cases := map[string]string{
		"image href oversized PNG": fmt.Sprintf(
			`<svg xmlns="http://www.w3.org/2000/svg" width="1" height="1"><image width="1" height="1" href="data:image/png;base64,%s"/></svg>`, bombB64),
		"image xlink:href oversized PNG": fmt.Sprintf(
			`<svg xmlns="http://www.w3.org/2000/svg" xmlns:xl="http://www.w3.org/1999/xlink" width="1" height="1"><image width="1" height="1" xl:href="data:image/png;base64,%s"/></svg>`, bombB64),
		"feImage href oversized PNG": fmt.Sprintf(
			`<svg xmlns="http://www.w3.org/2000/svg" width="1" height="1"><defs><filter id="f"><feImage href="data:image/png;base64,%s"/></filter></defs><rect width="1" height="1" filter="url(#f)"/></svg>`, bombB64),
		"nested data:image/svg+xml in image": fmt.Sprintf(
			`<svg xmlns="http://www.w3.org/2000/svg" width="1" height="1"><image width="1" height="1" href="data:image/svg+xml;base64,%s"/></svg>`, nestedImageSVG),
		"nested data:image/svg+xml in use": fmt.Sprintf(
			`<svg xmlns="http://www.w3.org/2000/svg" width="1" height="1"><use href="data:image/svg+xml;base64,%s#g"/></svg>`, nestedGroupSVG),
		"nested data:image/svg+xml in fill url()": fmt.Sprintf(
			`<svg xmlns="http://www.w3.org/2000/svg" width="1" height="1"><rect width="1" height="1" fill="url(data:image/svg+xml;base64,%s#p)"/></svg>`, nestedPatternSVG),
		"css escaped url() in style element": fmt.Sprintf(
			`<svg xmlns="http://www.w3.org/2000/svg" width="1" height="1"><style>rect { fill: u\72\6c ("\64 ata:image/svg+xml;base64,%s#p"); }</style><rect width="1" height="1"/></svg>`, nestedPatternSVG),
		"css line-continuation url() in style": fmt.Sprintf(
			"<svg xmlns=\"http://www.w3.org/2000/svg\" width=\"1\" height=\"1\"><style>rect { fill: url(\"da\\\nta:image/svg+xml;base64,%s#p\"); }</style><rect width=\"1\" height=\"1\"/></svg>", nestedPatternSVG),
		"css unclosed string before url()": fmt.Sprintf(
			"<svg xmlns=\"http://www.w3.org/2000/svg\" width=\"1\" height=\"1\"><style>a{font-family:\"x\n}rect{fill:url(\"data:image/svg+xml;base64,%s#p\");}</style><rect width=\"1\" height=\"1\"/></svg>", nestedPatternSVG),
		"eof-closed url() in presentation attribute": fmt.Sprintf(
			`<svg xmlns="http://www.w3.org/2000/svg" width="1" height="1"><rect width="1" height="1" fill='url("data:image/svg+xml;base64,%s#p'/></svg>`, nestedPatternSVG),
		"css @import split by XML comment": `<svg xmlns="http://www.w3.org/2000/svg" width="1" height="1"><style>@im<!--x-->port "data:text/css,rect{fill:red}";</style><rect width="1" height="1"/></svg>`,
		"xml-stylesheet processing instruction": fmt.Sprintf(
			`<?xml-stylesheet type="text/css" href="data:text/css,rect{fill:url(data:image/svg+xml;base64,%s#p)}"?><svg xmlns="http://www.w3.org/2000/svg" width="1" height="1"><rect width="1" height="1"/></svg>`, nestedPatternSVG),
		"XInclude data URI": fmt.Sprintf(
			`<svg xmlns="http://www.w3.org/2000/svg" xmlns:xi="http://www.w3.org/2001/XInclude" width="1" height="1"><xi:include href="data:image/svg+xml;base64,%s"/></svg>`, nestedImageSVG),
		"style attribute literal LF in CSS string": fmt.Sprintf(
			"<svg xmlns=\"http://www.w3.org/2000/svg\" width=\"1\" height=\"1\"><rect width=\"1\" height=\"1\" style=\"x:'A\n' ; fill: url(data:image/svg+xml;base64,%s#p) ; y:'\"/></svg>", nestedPatternSVG),
		"style attribute literal CR in CSS string": fmt.Sprintf(
			"<svg xmlns=\"http://www.w3.org/2000/svg\" width=\"1\" height=\"1\"><rect width=\"1\" height=\"1\" style=\"x:'A\r' ; fill: url(data:image/svg+xml;base64,%s#p) ; y:'\"/></svg>", nestedPatternSVG),
		"style attribute entity newline in CSS string": fmt.Sprintf(
			`<svg xmlns="http://www.w3.org/2000/svg" width="1" height="1"><rect width="1" height="1" style="x:'A&#10; ; fill: url(data:image/svg+xml;base64,%s#p) ; y:'"/></svg>`, nestedPatternSVG),
		"style attribute comment opener in CSS string": fmt.Sprintf(
			`<svg xmlns="http://www.w3.org/2000/svg" width="1" height="1"><rect width="1" height="1" style="x:'/*' ; fill: url(data:image/svg+xml;base64,%s#p) ; y:'*/'"/></svg>`, nestedPatternSVG),
		"style attribute fake quoted url spanning fill": fmt.Sprintf(
			`<svg xmlns="http://www.w3.org/2000/svg" width="1" height="1"><rect width="1" height="1" style='x:"url(&#39;#a" ; fill: url(data:image/svg+xml;base64,%s#p) ; y:"&#39;)"'/></svg>`, nestedPatternSVG),
		"style element child breaking url()": fmt.Sprintf(
			`<svg xmlns="http://www.w3.org/2000/svg" width="1" height="1"><style>rect{fill:<g>x</g>url(data:image/svg+xml;base64,%s#p)}</style><rect width="1" height="1"/></svg>`, nestedPatternSVG),
		"style element child breaking @import":        `<svg xmlns="http://www.w3.org/2000/svg" width="1" height="1"><style>@<g>x</g>import "data:text/css,rect{fill:red}";</style><rect width="1" height="1"/></svg>`,
		"nested style element":                        `<svg xmlns="http://www.w3.org/2000/svg" width="1" height="1"><style><style>rect{fill:red}</style></style><rect width="1" height="1"/></svg>`,
		"processing instruction inside style element": `<svg xmlns="http://www.w3.org/2000/svg" width="1" height="1"><style><?pi x?>rect{fill:red}</style><rect width="1" height="1"/></svg>`,
	}
	for name, svg := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := RasterizeWithin([]byte(svg), 16); !errors.Is(err, ErrInvalidImage) {
				t.Fatalf("RasterizeWithin: err = %v, want ErrInvalidImage", err)
			}
		})
	}

	// Direct rasterizeSVG defenses for inputs bimg's type sniffer currently
	// rejects on its own: gzip-compressed .svgz and DTD internal subsets.
	t.Run("gzipped svgz", func(t *testing.T) {
		var svgz bytes.Buffer
		gw := gzip.NewWriter(&svgz)
		if _, err := gw.Write([]byte(`<svg xmlns="http://www.w3.org/2000/svg" width="1" height="1"><rect width="1" height="1"/></svg>`)); err != nil {
			t.Fatal(err)
		}
		if err := gw.Close(); err != nil {
			t.Fatal(err)
		}
		if NeedsRasterizing(svgz.Bytes()) {
			t.Fatal("NeedsRasterizing(svgz) = true, want false")
		}
		if _, err := rasterizeSVG(svgz.Bytes(), 16); !errors.Is(err, ErrInvalidImage) {
			t.Fatalf("rasterizeSVG(svgz): err = %v, want ErrInvalidImage", err)
		}
	})
	t.Run("DTD internal subset entity smuggling", func(t *testing.T) {
		dtd := fmt.Sprintf(`<!DOCTYPE svg [<!ENTITY x '<image width="1" height="1" href="data:image/png;base64,%s"/>'>]><svg xmlns="http://www.w3.org/2000/svg" width="1" height="1">&x;</svg>`, tinyB64)
		if _, err := rasterizeSVG([]byte(dtd), 16); !errors.Is(err, ErrInvalidImage) {
			t.Fatalf("rasterizeSVG(dtd): err = %v, want ErrInvalidImage", err)
		}
	})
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

// encodeJPEG encodes img as a quality 100 JPEG.
func encodeJPEG(t *testing.T, img image.Image) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 100}); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// flatImage is a width×height image of one color.
func flatImage(width, height int, c color.NRGBA) *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, width, height))
	for i := 0; i < len(img.Pix); i += 4 {
		copy(img.Pix[i:], []byte{c.R, c.G, c.B, c.A})
	}
	return img
}

type iccTag struct {
	sig  string
	data []byte
}

func iccFixed(v float64) []byte {
	return binary.BigEndian.AppendUint32(nil, uint32(int32(math.Round(v*65536))))
}

func iccXYZ(x, y, z float64) []byte {
	return slices.Concat([]byte("XYZ \x00\x00\x00\x00"), iccFixed(x), iccFixed(y), iccFixed(z))
}

// iccGamma is a curv tag for a pure power curve, padded to four bytes.
func iccGamma(gamma float64) []byte {
	return binary.BigEndian.AppendUint16([]byte("curv\x00\x00\x00\x00\x00\x00\x00\x01"), uint16(math.Round(gamma*256)))
}

// iccD50 is the D50 white point of every test profile.
var iccD50 = iccXYZ(0.9642, 1, 0.8249)

// testICCProfile assembles an ICC v2 display profile for colorSpace, "RGB "
// or "GRAY", so a test can tag an image without a profile file.
func testICCProfile(colorSpace string, tags ...iccTag) []byte {
	header := make([]byte, 128)
	copy(header[8:], "\x02\x10\x00\x00mntr"+colorSpace+"XYZ ")
	copy(header[36:], "acsp")
	copy(header[68:], iccD50[8:])
	table := binary.BigEndian.AppendUint32(nil, uint32(len(tags)))
	var body []byte
	offset := 128 + 4 + 12*len(tags)
	for _, tag := range tags {
		table = append(table, tag.sig...)
		table = binary.BigEndian.AppendUint32(table, uint32(offset+len(body)))
		table = binary.BigEndian.AppendUint32(table, uint32(len(tag.data)))
		body = append(body, tag.data...)
		body = append(body, make([]byte, -len(body)&3)...)
	}
	profile := slices.Concat(header, table, body)
	binary.BigEndian.PutUint32(profile, uint32(len(profile)))
	return profile
}

// adobeRGBProfile is a matrix/TRC profile with Adobe RGB (1998)'s
// D50-adapted primaries and gamma.
func adobeRGBProfile() []byte {
	trc := iccGamma(563.0 / 256)
	return testICCProfile("RGB ",
		iccTag{"wtpt", iccD50},
		iccTag{"rXYZ", iccXYZ(0.6097, 0.3111, 0.0195)},
		iccTag{"gXYZ", iccXYZ(0.2053, 0.6257, 0.0609)},
		iccTag{"bXYZ", iccXYZ(0.1492, 0.0632, 0.7446)},
		iccTag{"rTRC", trc}, iccTag{"gTRC", trc}, iccTag{"bTRC", trc})
}

// grayGamma18Profile is a grey profile with a pure 1.8 gamma, like
// Photoshop's Gray Gamma 1.8.
func grayGamma18Profile() []byte {
	return testICCProfile("GRAY", iccTag{"wtpt", iccD50}, iccTag{"kTRC", iccGamma(1.8)})
}

// iccSegment is the JPEG APP2 payload that embeds profile.
func iccSegment(profile []byte) []byte {
	return append([]byte("ICC_PROFILE\x00\x01\x01"), profile...)
}

// exifOrientation is an APP1 payload whose only tag is EXIF orientation o.
func exifOrientation(o byte) []byte {
	return slices.Concat([]byte("Exif\x00\x00II*\x00\x08\x00\x00\x00\x01\x00\x12\x01\x03\x00\x01\x00\x00\x00"),
		[]byte{o}, make([]byte, 7))
}

// Encodes strip the embedded profile, so a source tagged with another
// profile has to be converted to sRGB first. Read as sRGB, Adobe RGB
// 40,180,70 looks washed out.
func TestEncodesConvertEmbeddedProfilesToSRGB(t *testing.T) {
	adobe := iccSegment(adobeRGBProfile())
	green := color.NRGBA{R: 40, G: 180, B: 70, A: 255}
	tagged := withJPEGSegment(t, encodeJPEG(t, flatImage(64, 64, green)), 0xe2, adobe)
	// Large enough to be shrunk on load, for which bimg reloaded a turned
	// JPEG from a copy without its profile.
	turned := withJPEGSegment(t, withJPEGSegment(t, encodeJPEG(t, flatImage(1600, 1200, green)), 0xe2, adobe), 0xe1, exifOrientation(6))
	grey := image.NewGray(image.Rect(0, 0, 64, 64))
	for i := range grey.Pix {
		grey.Pix[i] = 75
	}
	// libvips refuses a grey profile for an image it has already made RGB.
	greyTagged := withJPEGSegment(t, encodeJPEG(t, grey), 0xe2, iccSegment(grayGamma18Profile()))

	pngWithin := func(src []byte) func() ([]byte, error) {
		return func() ([]byte, error) { out, _, _, err := EncodePNGWithin(src, 64, 64); return out, err }
	}
	adobeGreen := [3]int{0, 181, 58} // Adobe RGB 40,180,70 in sRGB
	for _, tc := range []struct {
		name   string
		encode func() ([]byte, error)
		want   [3]int
		// Lossy WebP moves a saturated color by up to about a dozen
		// levels; unconverted, red stays near 40.
		tolerance int
	}{
		{"EncodePNGWithin", pngWithin(tagged), adobeGreen, 16},
		{"GenerateVariants", func() ([]byte, error) {
			result, err := GenerateVariants(tagged, []int{300})
			if err != nil {
				return nil, err
			}
			return result.Variants[0].Data, nil
		}, adobeGreen, 16},
		{"EncodeWebPWithin turned and shrunk", func() ([]byte, error) {
			out, _, _, err := EncodeWebPWithin(turned, 300, 400)
			return out, err
		}, adobeGreen, 16},
		{"EncodePNGWithin grey", pngWithin(greyTagged), [3]int{93, 93, 93}, 2}, // Gray Gamma 1.8 75 in sRGB
	} {
		out, err := tc.encode()
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		decoded, _, err := image.Decode(bytes.NewReader(out))
		if err != nil {
			t.Fatalf("%s: decode: %v", tc.name, err)
		}
		bounds := decoded.Bounds()
		r, g, b, _ := decoded.At(bounds.Dx()/2, bounds.Dy()/2).RGBA()
		got := [3]int{int(r >> 8), int(g >> 8), int(b >> 8)}
		for i := range got {
			if abs(got[i]-tc.want[i]) > tc.tolerance {
				t.Errorf("%s: pixel = %v, want about %v", tc.name, got, tc.want)
				break
			}
		}
	}
}

// The bounds apply to the image as drawn: a 1600x1200 JPEG with EXIF
// orientation 6 is drawn 1200x1600.
func TestEncodeWithinBoundsTheRotatedImage(t *testing.T) {
	src := withJPEGSegment(t, largeTestJPEG(t, 1600, 1200), 0xe1, exifOrientation(6))
	_, width, height, err := EncodeWebPWithin(src, 1000, 1000)
	if err != nil {
		t.Fatal(err)
	}
	if width != 750 || height != 1000 {
		t.Fatalf("encoded %dx%d, want 750x1000", width, height)
	}
}

var (
	markRed  = color.NRGBA{R: 220, G: 30, B: 30, A: 255}
	markBlue = color.NRGBA{R: 30, G: 30, B: 220, A: 255}
)

// markedImage is blue with a red block over the left third of its top half,
// so a turn, a flip or a stretch moves the red.
func markedImage(width, height int) *image.NRGBA {
	img := flatImage(width, height, markBlue)
	for y := range height / 2 {
		for x := range width / 3 {
			img.SetNRGBA(x, y, markRed)
		}
	}
	return img
}

// marked reports whether the point of markedImage at u, v, fractions of its
// width and height, is red, and whether it lies too near the block's edge to
// tell after resizing.
func marked(u, v float64) (red, nearEdge bool) {
	const margin = 0.08
	return u < 1.0/3 && v < 0.5, math.Abs(u-1.0/3) < margin || math.Abs(v-0.5) < margin
}

// storedPoint maps a point of an image drawn with EXIF orientation 3, 6 or 8,
// as fractions of its drawn width and height, to the same point as stored.
func storedPoint(orientation byte, u, v float64) (float64, float64) {
	switch orientation {
	case 3:
		return 1 - u, 1 - v
	case 6:
		return v, 1 - u
	case 8:
		return 1 - v, u
	}
	return u, v
}

// requireMarkedUpright checks that out is markedImage drawn with orientation,
// width×height.
func requireMarkedUpright(t *testing.T, name string, out []byte, orientation byte, width, height int) {
	t.Helper()
	decoded, _, err := image.Decode(bytes.NewReader(out))
	if err != nil {
		t.Fatalf("%s: decode: %v", name, err)
	}
	bounds := decoded.Bounds()
	if bounds.Dx() != width || bounds.Dy() != height {
		t.Errorf("%s: encoded %dx%d, want %dx%d", name, bounds.Dx(), bounds.Dy(), width, height)
		return
	}
	const grid = 10
	for j := range grid {
		for i := range grid {
			u, v := (float64(i)+0.5)/grid, (float64(j)+0.5)/grid
			red, nearEdge := marked(storedPoint(orientation, u, v))
			if nearEdge {
				continue
			}
			r, _, b, _ := decoded.At(int(u*float64(width)), int(v*float64(height))).RGBA()
			if r > b != red {
				t.Errorf("%s: the point drawn at %.2f, %.2f is red = %v, want %v", name, u, v, r > b, red)
				return
			}
		}
	}
}

// Every encode draws a source turned by its EXIF orientation, at its size as
// drawn. bimg shrinks a large JPEG or WebP on load by reloading it, and
// reloaded a WebP unturned, then stretched it to the turned size.
func TestEncodesTurnSourcesUpright(t *testing.T) {
	img := markedImage(1200, 800)
	jpg := encodeJPEG(t, img)
	for _, orientation := range []byte{3, 6, 8} {
		exif := exifOrientation(orientation)
		width, height := 300, 200
		if orientation != 3 {
			width, height = height, width
		}
		for format, src := range map[string][]byte{
			"JPEG": withJPEGSegment(t, jpg, 0xe1, exif),
			"WebP": webpWithEXIF(t, img, exif),
		} {
			name := fmt.Sprintf("%s orientation %d", format, orientation)
			within, _, _, err := EncodeWebPWithin(src, 300, 300)
			if err != nil {
				t.Fatalf("%s: EncodeWebPWithin: %v", name, err)
			}
			requireMarkedUpright(t, name+" EncodeWebPWithin", within, orientation, width, height)
			variants, err := GenerateVariants(src, []int{width / 2})
			if err != nil {
				t.Fatalf("%s: GenerateVariants: %v", name, err)
			}
			requireMarkedUpright(t, name+" GenerateVariants", variants.Variants[1].Data, orientation, width/2, height/2)
		}
	}
}

func le24(v int) []byte { return []byte{byte(v), byte(v >> 8), byte(v >> 16)} }

// webpChunk is a RIFF chunk, padded to an even length.
func webpChunk(fourCC string, payload ...[]byte) []byte {
	body := slices.Concat(payload...)
	out := binary.LittleEndian.AppendUint32([]byte(fourCC), uint32(len(body)))
	out = append(out, body...)
	if len(body)%2 == 1 {
		out = append(out, 0)
	}
	return out
}

// riffWebP is a WebP file of chunks.
func riffWebP(chunks ...[]byte) []byte {
	body := slices.Concat(append([][]byte{[]byte("WEBP")}, chunks...)...)
	return slices.Concat(binary.LittleEndian.AppendUint32([]byte("RIFF"), uint32(len(body))), body)
}

// stillWebP encodes png as a lossy WebP with no alpha, whose one chunk is
// "VP8 ".
func stillWebP(t *testing.T, png []byte) []byte {
	t.Helper()
	still, err := bimg.NewImage(png).Process(bimg.Options{Type: bimg.WEBP, Quality: 90, StripMetadata: true})
	if err != nil {
		t.Fatal(err)
	}
	if string(still[12:16]) != "VP8 " {
		t.Fatalf("encoded a %q WebP, want a simple lossy one", still[12:16])
	}
	return still
}

// webpWithEXIF is img as a lossy WebP carrying exif, an APP1 payload.
func webpWithEXIF(t *testing.T, img image.Image, exif []byte) []byte {
	t.Helper()
	var raw bytes.Buffer
	if err := png.Encode(&raw, img); err != nil {
		t.Fatal(err)
	}
	bounds := img.Bounds()
	return riffWebP(
		webpChunk("VP8X", []byte{0x08, 0, 0, 0}, le24(bounds.Dx()-1), le24(bounds.Dy()-1)),
		stillWebP(t, raw.Bytes())[12:],
		webpChunk("EXIF", bytes.TrimPrefix(exif, []byte("Exif\x00\x00"))))
}

// animatedTestWebP wraps a still lossy WebP's bitstream in a two-frame
// animation.
func animatedTestWebP(t *testing.T, width, height int) []byte {
	t.Helper()
	still := stillWebP(t, testPNG(t, width, height))
	frame := webpChunk("ANMF", le24(0), le24(0), le24(width-1), le24(height-1), le24(100), []byte{0}, still[12:])
	return riffWebP(
		webpChunk("VP8X", []byte{0x02, 0, 0, 0}, le24(width-1), le24(height-1)),
		webpChunk("ANIM", []byte{0, 0, 0, 0, 0, 0}),
		frame, frame)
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
		{"JPEG drawn 1080x1920", withJPEGSegment(t, largeTestJPEG(t, 1920, 1080), 0xe1, exifOrientation(6)), 608, 1080},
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

// A kept upload's pixel data has to decode as well as its header: a WebP
// whose image data stops after its first partition reads as 160x90, and was
// stored.
func TestKeepOrEncodeWebPWithinRefusesUndecodablePixels(t *testing.T) {
	vp8 := stillWebP(t, testPNG(t, 160, 90))[20:]
	firstPartition := int(vp8[0]>>5) | int(vp8[1])<<3 | int(vp8[2])<<11
	damaged := riffWebP(webpChunk("VP8 ", vp8[:10+firstPartition]))
	if size, err := bimg.NewImage(damaged).Size(); err != nil || size.Width != 160 || size.Height != 90 {
		t.Fatalf("the damaged WebP's header reads as %+v (%v), want 160x90", size, err)
	}
	if _, _, err := KeepOrEncodeWebPWithin(damaged, 1920, 1080); !errors.Is(err, ErrInvalidImage) {
		t.Fatalf("KeepOrEncodeWebPWithin: %v, want ErrInvalidImage", err)
	}

	// One too large to keep fails in the encoder, or, turned by its EXIF
	// orientation, while libvips turns it upright. Both answered 500 rather
	// than 400.
	vp8 = stillWebP(t, testPNG(t, 2400, 1350))[20:]
	firstPartition = int(vp8[0]>>5) | int(vp8[1])<<3 | int(vp8[2])<<11
	oversized := riffWebP(webpChunk("VP8 ", vp8[:10+firstPartition]))
	if _, _, err := KeepOrEncodeWebPWithin(oversized, 1920, 1080); !errors.Is(err, ErrInvalidImage) {
		t.Fatalf("KeepOrEncodeWebPWithin, oversized: %v, want ErrInvalidImage", err)
	}
	turned := riffWebP(
		webpChunk("VP8X", []byte{0x08, 0, 0, 0}, le24(2400-1), le24(1350-1)),
		webpChunk("VP8 ", vp8[:10+firstPartition]),
		webpChunk("EXIF", bytes.TrimPrefix(exifOrientation(6), []byte("Exif\x00\x00"))))
	if _, _, err := KeepOrEncodeWebPWithin(turned, 1920, 1080); !errors.Is(err, ErrInvalidImage) {
		t.Fatalf("KeepOrEncodeWebPWithin, turned: %v, want ErrInvalidImage", err)
	}
}
