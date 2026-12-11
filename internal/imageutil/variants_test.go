//go:build !silo_node

package imageutil

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"reflect"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/h2non/bimg"
	"go.n16f.net/thumbhash"
)

func TestGenerateVariantsPreservesEncodes(t *testing.T) {
	for _, tc := range []struct {
		width, height int
		wantSizes     [6][2]int
	}{
		{320, 180, [6][2]int{{320, 180}, {320, 180}, {320, 180}, {320, 180}, {320, 180}, {300, 169}}},
		{800, 4800, [6][2]int{{640, 3840}, {800, 4800}, {780, 4680}, {500, 3000}, {500, 3000}, {300, 1800}}},
		{4000, 2000, [6][2]int{{3840, 1920}, {1920, 960}, {780, 390}, {500, 250}, {500, 250}, {300, 150}}},
	} {
		t.Run(fmt.Sprintf("%dx%d", tc.width, tc.height), func(t *testing.T) {
			data := largeTestJPEG(t, tc.width, tc.height)
			widths := []int{300, 1920, 500, 780, 500}
			got, err := GenerateVariants(data, widths)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(widths, []int{300, 1920, 500, 780, 500}) {
				t.Fatal("mutated requested widths")
			}
			if got.Ext != ".webp" || len(got.Variants) != 6 {
				t.Fatalf("unexpected result: %#v", got)
			}
			for i, key := range []string{"original", "w1920", "w780", "w500", "w500", "w300"} {
				variant := got.Variants[i]
				if variant.Key != key || bimg.DetermineImageType(variant.Data) != bimg.WEBP {
					t.Fatalf("variant %d: key = %q, want %q with WebP data", i, variant.Key, key)
				}
				size, err := bimg.NewImage(variant.Data).Size()
				if err != nil {
					t.Fatal(err)
				}
				if want := tc.wantSizes[i]; size.Width != want[0] || size.Height != want[1] {
					t.Fatalf("variant %s = %dx%d, want %dx%d", key, size.Width, size.Height, want[0], want[1])
				}
			}
			before := bytes.Clone(got.Variants[4].Data)
			got.Variants[3].Data[0] ^= 0xff
			if !bytes.Equal(got.Variants[4].Data, before) {
				t.Fatal("duplicate variants share mutable buffers")
			}
		})
	}
}

// useDecodeBudget replaces the process's decode budget with one sized for a
// node with memoryBytes of memory, for the length of the test.
func useDecodeBudget(t *testing.T, memoryBytes int64) *decodeBudget {
	t.Helper()
	budget, previous := newDecodeBudget(memoryBytes), decodes
	decodes = func() *decodeBudget { return budget }
	t.Cleanup(func() { decodes = previous })
	return budget
}

// TestSourcesOverThePixelLimitAreRejected pins the limit on declared pixels
// for every function that hands source bytes to libvips. A small file can
// declare a raster of gigabytes, so the check has to come before the decode
// on each path, not only on the avatar one.
func TestSourcesOverThePixelLimitAreRejected(t *testing.T) {
	assertSourceRejected(t, withPNGDimensions(t, testPNG(t, 64, 64), 10_001, 10_000))
}

// TestFormatsTheBudgetCannotBoundAreRefused pins that no upload path decodes
// a format whose width and height do not bound its cost: an SVG can embed
// images larger than its canvas, a TIFF can carry any number of samples per
// pixel, and an AVIF or HEIF can declare a canvas smaller than its coded
// image.
func TestFormatsTheBudgetCannotBoundAreRefused(t *testing.T) {
	t.Run("svg", func(t *testing.T) {
		assertSourceRejected(t, []byte(`<svg xmlns="http://www.w3.org/2000/svg" width="8" height="8"><rect width="8" height="8"/></svg>`))
	})
	t.Run("tiff", func(t *testing.T) {
		tiff, err := bimg.NewImage(testPNG(t, 8, 8)).Process(bimg.Options{Type: bimg.TIFF})
		if err != nil {
			t.Fatal(err)
		}
		if bimg.DetermineImageType(tiff) != bimg.TIFF {
			t.Fatal("fixture is not a TIFF")
		}
		assertSourceRejected(t, tiff)
	})
	t.Run("avif", func(t *testing.T) {
		avif, err := base64.StdEncoding.DecodeString(tinyAVIF)
		if err != nil {
			t.Fatal(err)
		}
		if bimg.DetermineImageType(avif) != bimg.AVIF {
			t.Fatal("fixture is not an AVIF")
		}
		assertSourceRejected(t, avif)
	})
}

// tinyAVIF is an 8x8 AVIF, base64-encoded.
const tinyAVIF = "AAAAHGZ0eXBhdmlmAAAAAG1pZjFhdmlmbWlhZgAAARdtZXRhAAAAAAAAACFoZGxyAAAAAAAAAABwaWN0AAAAAAAAAAAAAAAAAAAAADRpbG9jAAAAAERAAAIAAQAAAAABOwABAAAAAAAAACMAAgAAAAABXgABAAAAAAAAAL4AAAA4aWluZgAAAAAAAgAAABVpbmZlAgAAAAABAABhdjAxAAAAABVpbmZlAgAAAQACAABFeGlmAAAAAA5waXRtAAAAAAABAAAAVmlwcnAAAAA4aXBjbwAAAAxhdjFDgQAMAAAAABRpc3BlAAAAAAAAAAgAAAAIAAAAEHBpeGkAAAAAAwgICAAAABZpcG1hAAAAAAAAAAEAAQOBAgMAAAAaaXJlZgAAAAAAAAAOY2RzYwACAAEAAQAAAOltZGF0EgAKCBgIv2yAhoNCMhUcR4eF3cAALAAAAJA1jjx+mJmzC2oAAAAGRXhpZgAASUkqAAgAAAAGABIBAwABAAAAAQAAABoBBQABAAAAVgAAABsBBQABAAAAXgAAACgBAwABAAAAAgAAABMCAwABAAAAAQAAAGmHBAABAAAAZgAAAAAAAAAvGQEA6AMAAC8ZAQDoAwAABgAAkAcABAAAADAyMTABkQcABAAAAAECAwAAoAcABAAAADAxMDABoAMAAQAAAP//AAACoAQAAQAAAAgAAAADoAQAAQAAAAgAAAAAAAAA"

func assertSourceRejected(t *testing.T, data []byte) {
	t.Helper()
	for name, process := range map[string]func() error{
		"GenerateVariants":       func() error { _, err := GenerateVariants(data, []int{300}); return err },
		"GenerateSquareVariants": func() error { _, err := GenerateSquareVariants(data, []int{256}); return err },
		"EncodeWebPWidth":        func() error { _, err := EncodeWebPWidth(data, 300); return err },
		"EncodeWebPWithin":       func() error { _, _, _, err := EncodeWebPWithin(data, 300, 300); return err },
		"EncodePNGWithin":        func() error { _, _, _, err := EncodePNGWithin(data, 300, 300); return err },
		"Thumbhash":              func() error { _, err := Thumbhash(data); return err },
		"CheckImage":             func() error { return CheckImage(data) },
	} {
		if err := process(); !errors.Is(err, ErrInvalidImage) {
			t.Errorf("%s: err = %v, want ErrInvalidImage", name, err)
		}
	}
}

// TestSmallNodeAcceptsOnlyWhatItCanHold pins the limit a node's memory sets
// below the general one: a source must fit the node's whole decode budget.
func TestSmallNodeAcceptsOnlyWhatItCanHold(t *testing.T) {
	useDecodeBudget(t, int64(1)<<30)
	assertSourceRejected(t, withPNGDimensions(t, testPNG(t, 64, 64), 6_000, 5_000))
	if _, err := GenerateVariants(largeTestJPEG(t, 1920, 1080), []int{300}); err != nil {
		t.Fatalf("a 1080p source on a 1 GiB node: %v", err)
	}
}

// TestDecodeBudgetBoundsSourcesInFlight pins the bound on pixels being
// decoded at once: with the budget held, another source waits, gives up with
// ErrBusy and decodes nothing, and is accepted once the budget is released.
func TestDecodeBudgetBoundsSourcesInFlight(t *testing.T) {
	budget := useDecodeBudget(t, int64(1)<<30)
	previousWait := maxDecodeWait
	maxDecodeWait = time.Millisecond
	t.Cleanup(func() { maxDecodeWait = previousWait })

	release, err := budget.reserve(bimg.ImageSize{Width: int(budget.pixels), Height: 1})
	if err != nil {
		t.Fatal(err)
	}
	data := largeTestJPEG(t, 320, 180)
	if _, err := GenerateVariants(data, []int{300}); !errors.Is(err, ErrBusy) {
		t.Fatalf("with the budget held: err = %v, want ErrBusy", err)
	}
	if _, err := GenerateVariants(data[:len(data)/2], []int{300}); !errors.Is(err, ErrBusy) || SourceUnusable(err, data[:len(data)/2]) {
		t.Fatalf("damaged source with the budget held: err = %v, want ErrBusy and not the source's fault", err)
	}
	if _, err := Thumbhash(data); !errors.Is(err, ErrBusy) {
		t.Fatalf("thumbhash with the budget held: err = %v, want ErrBusy", err)
	}
	release()
	if _, err := GenerateVariants(data, []int{300}); err != nil {
		t.Fatalf("after release: %v", err)
	}
}

// TestDecodeBudgetReturnsFreedMemoryOnceIdle pins when malloc's free pages go
// back to the operating system: only once the budget has stayed empty for a
// whole idleReleaseDelay. A reservation taken during the delay, whether still
// held or already released, cancels that release.
func TestDecodeBudgetReturnsFreedMemoryOnceIdle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		budget := newDecodeBudget(int64(1) << 30)
		var frees atomic.Int32
		budget.freeMemory = func() { frees.Add(1) }
		reserve := func() func() {
			t.Helper()
			release, err := budget.reserve(bimg.ImageSize{Width: 10, Height: 10})
			if err != nil {
				t.Fatal(err)
			}
			return release
		}
		wait := func(d time.Duration, wantFrees int32, when string) {
			t.Helper()
			time.Sleep(d) //nolint:forbidigo // synctest fake clock: sleeping advances time; nothing waits on the real clock.
			synctest.Wait()
			if got := frees.Load(); got != wantFrees {
				t.Fatalf("%s: %d frees, want %d", when, got, wantFrees)
			}
		}

		reserve()()
		wait(time.Second, 0, "before the delay ended")
		held := reserve()
		wait(idleReleaseDelay, 0, "a decode held the budget when the delay ended")

		held()
		wait(idleReleaseDelay/2, 0, "halfway through the delay")
		reserve()()
		wait(idleReleaseDelay/2+time.Second, 0, "a decode ran during the delay")
		wait(idleReleaseDelay/2, 1, "the budget stayed empty for the whole delay")
	})
}

// A variant set's revision names its objects, so its bytes must never change:
// every catalog key stored before the revision moved here stays reachable only
// while this value stays what imagecache computed. The literal is that
// function's output for the fixture, recorded before the move.
func TestVariantResultRevisionGolden(t *testing.T) {
	result := &VariantResult{
		Ext:      ".webp",
		Variants: []Variant{{Key: "w300", Data: []byte("b")}, {Key: "original", Data: []byte("a")}},
	}
	const want = "b2f361bf5e8f8a9bcfcbeda9f1bade261684803fb7634abfc93e36ebd9d0d96a"
	if got := result.Revision(); got != want {
		t.Fatalf("Revision() = %q, want %q", got, want)
	}
}

// The ladder resizes and hashes the decoded source itself, so it is where a
// dropped alpha band, transparent pixels bleeding into opaque ones, or
// swapped channels would show: a PNG transparent on its left half and red
// on its right must stay so in every variant and in the thumbhash.
func TestGenerateVariantsWithThumbhashKeepsAlphaAndColor(t *testing.T) {
	src := flatImage(800, 400, color.NRGBA{R: 220, G: 30, B: 30, A: 255})
	for y := range 400 {
		for x := range 400 {
			src.SetNRGBA(x, y, color.NRGBA{B: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, src); err != nil {
		t.Fatal(err)
	}
	result, hash, err := GenerateVariantsWithThumbhash(buf.Bytes(), []int{300})
	if err != nil {
		t.Fatal(err)
	}
	requireHalves := func(name string, img image.Image, minAlpha uint32) {
		t.Helper()
		bounds := img.Bounds()
		y := bounds.Dy() / 2
		if _, _, _, a := img.At(bounds.Dx()/8, y).RGBA(); a>>8 > 255-minAlpha {
			t.Errorf("%s: left alpha = %d, want transparent", name, a>>8)
		}
		r, g, b, a := color.NRGBAModel.Convert(img.At(bounds.Dx()*7/8, y)).RGBA()
		if a>>8 < minAlpha || r>>8 < 180 || g>>8 > 80 || b>>8 > 80 {
			t.Errorf("%s: right pixel = %d,%d,%d,%d, want opaque red", name, r>>8, g>>8, b>>8, a>>8)
		}
	}
	for _, variant := range result.Variants {
		decoded, err := decodeUpright(variant.Data)
		if err != nil {
			t.Fatal(err)
		}
		raster, err := decoded.rgba()
		decoded.release()
		if err != nil {
			t.Fatal(err)
		}
		requireHalves(variant.Key, raster, 240)
		if variant.Key == "original" {
			continue // not resized; WebP's shared chroma tints its edge anyway
		}
		// At the edge, a resize that ignored alpha would mix the transparent
		// pixels' blue into the first mostly opaque one.
		edge := raster.Rect.Dx() / 4
		for raster.NRGBAAt(edge, raster.Rect.Dy()/2).A < 128 {
			edge++
		}
		if blue := raster.NRGBAAt(edge, raster.Rect.Dy()/2).B; blue > 70 {
			t.Errorf("%s: blue %d bled into the opaque half", variant.Key, blue)
		}
	}
	hashBytes, err := base64.StdEncoding.DecodeString(hash)
	if err != nil {
		t.Fatal(err)
	}
	placeholder, err := thumbhash.DecodeImage(hashBytes)
	if err != nil {
		t.Fatal(err)
	}
	requireHalves("thumbhash", placeholder, 160)
}
