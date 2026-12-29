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

	cases := map[string]string{
		"image href oversized PNG": fmt.Sprintf(
			`<svg xmlns="http://www.w3.org/2000/svg" width="1" height="1"><image width="1" height="1" href="data:image/png;base64,%s"/></svg>`, bombB64),
		"feImage href oversized PNG": fmt.Sprintf(
			`<svg xmlns="http://www.w3.org/2000/svg" width="1" height="1"><defs><filter id="f"><feImage href="data:image/png;base64,%s"/></filter></defs><rect width="1" height="1" filter="url(#f)"/></svg>`, bombB64),
		"nested data:image/svg+xml in image": fmt.Sprintf(
			`<svg xmlns="http://www.w3.org/2000/svg" width="1" height="1"><image width="1" height="1" href="data:image/svg+xml;base64,%s"/></svg>`, nestedImageSVG),
		"nested data:image/svg+xml in fill url()": fmt.Sprintf(
			`<svg xmlns="http://www.w3.org/2000/svg" width="1" height="1"><rect width="1" height="1" fill="url(data:image/svg+xml;base64,%s#p)"/></svg>`, nestedPatternSVG),
		"css escaped url() in style element": fmt.Sprintf(
			`<svg xmlns="http://www.w3.org/2000/svg" width="1" height="1"><style>rect { fill: u\72\6c ("\64 ata:image/svg+xml;base64,%s#p"); }</style><rect width="1" height="1"/></svg>`, nestedPatternSVG),
		"css @import split by XML comment": `<svg xmlns="http://www.w3.org/2000/svg" width="1" height="1"><style>@im<!--x-->port "data:text/css,rect{fill:red}";</style><rect width="1" height="1"/></svg>`,
		"xml-stylesheet processing instruction": fmt.Sprintf(
			`<?xml-stylesheet type="text/css" href="data:text/css,rect{fill:url(data:image/svg+xml;base64,%s#p)}"?><svg xmlns="http://www.w3.org/2000/svg" width="1" height="1"><rect width="1" height="1"/></svg>`, nestedPatternSVG),
		"XInclude data URI": fmt.Sprintf(
			`<svg xmlns="http://www.w3.org/2000/svg" xmlns:xi="http://www.w3.org/2001/XInclude" width="1" height="1"><xi:include href="data:image/svg+xml;base64,%s"/></svg>`, nestedImageSVG),
		"style attribute literal LF in CSS string": fmt.Sprintf(
			"<svg xmlns=\"http://www.w3.org/2000/svg\" width=\"1\" height=\"1\"><rect width=\"1\" height=\"1\" style=\"x:'A\n' ; fill: url(data:image/svg+xml;base64,%s#p) ; y:'\"/></svg>", nestedPatternSVG),
		"style attribute fake quoted url spanning fill": fmt.Sprintf(
			`<svg xmlns="http://www.w3.org/2000/svg" width="1" height="1"><rect width="1" height="1" style='x:"url(&#39;#a" ; fill: url(data:image/svg+xml;base64,%s#p) ; y:"&#39;)"'/></svg>`, nestedPatternSVG),
		"style element child breaking url()": fmt.Sprintf(
			`<svg xmlns="http://www.w3.org/2000/svg" width="1" height="1"><style>rect{fill:<g>x</g>url(data:image/svg+xml;base64,%s#p)}</style><rect width="1" height="1"/></svg>`, nestedPatternSVG),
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

// exifOrientation is an APP1 payload whose only tag is EXIF orientation o.
func exifOrientation(o byte) []byte {
	return slices.Concat([]byte("Exif\x00\x00II*\x00\x08\x00\x00\x00\x01\x00\x12\x01\x03\x00\x01\x00\x00\x00"),
		[]byte{o}, make([]byte, 7))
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
