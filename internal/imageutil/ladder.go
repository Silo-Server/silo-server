//go:build !silo_node

package imageutil

/*
#cgo pkg-config: vips libwebp
#include <vips/vips.h>
#include <webp/encode.h>

typedef struct {
	void *data;
	size_t len;
} silo_blob;

// SILO_STRIP is how many rows silo_to_memory computes at a time.
#define SILO_STRIP 16

static guint32 silo_icc_u32(const unsigned char *p) {
	return ((guint32) p[0] << 24) | ((guint32) p[1] << 16) | ((guint32) p[2] << 8) | (guint32) p[3];
}

// Reports whether the ICC profile p of len bytes has the XYZ tag sig, whose
// value is within 0.002 of want on each of X, Y and Z.
static gboolean silo_icc_xyz_is(const unsigned char *p, size_t len, const char *sig, const double want[3]) {
	guint32 count = silo_icc_u32(p + 128);
	guint32 i;
	int k;

	for (i = 0; i < count && 132 + (size_t) (i + 1) * 12 <= len; i++) {
		const unsigned char *entry = p + 132 + (size_t) i * 12;
		guint32 offset = silo_icc_u32(entry + 4);
		guint32 size = silo_icc_u32(entry + 8);
		if (memcmp(entry, sig, 4) != 0) {
			continue;
		}
		if (size < 20 || offset > len || len - offset < 20 || memcmp(p + offset, "XYZ ", 4) != 0) {
			return FALSE;
		}
		for (k = 0; k < 3; k++) {
			double v = (gint32) silo_icc_u32(p + offset + 8 + 4 * k) / 65536.0;
			if (v < want[k] - 0.002 || v > want[k] + 0.002) {
				return FALSE;
			}
		}
		return TRUE;
	}
	return FALSE;
}

// Reports whether the ICC profile p of len bytes is the standard sRGB one
// (IEC 61966-2.1) for an RGB image: its header names an RGB color space and
// IEC as the maker of an sRGB device, as the widespread 3,144-byte HP profile
// does, and its red, green and blue colorants are sRGB's, adapted to D50. A
// profile that carries those labels with other primaries is converted.
// Converting from sRGB to sRGB changes nothing visible, and on a 3840x1600
// backdrop the conversion took three times as long as the rest of the decode.
static gboolean silo_icc_is_srgb(const unsigned char *p, size_t len) {
	static const double red[3] = {0.4361, 0.2225, 0.0139};
	static const double green[3] = {0.3851, 0.7169, 0.0971};
	static const double blue[3] = {0.1431, 0.0606, 0.7141};

	return len >= 132 &&
		memcmp(p + 16, "RGB ", 4) == 0 &&
		memcmp(p + 48, "IEC ", 4) == 0 &&
		memcmp(p + 52, "sRGB", 4) == 0 &&
		silo_icc_xyz_is(p, len, "rXYZ", red) &&
		silo_icc_xyz_is(p, len, "gXYZ", green) &&
		silo_icc_xyz_is(p, len, "bXYZ", blue);
}

// Reports whether in, an image with three or more bands, embeds the standard
// sRGB profile (silo_icc_is_srgb).
static gboolean silo_profile_is_srgb(VipsImage *in) {
	const void *data;
	size_t len;

	if (in->Bands < 3 || vips_image_get_blob(in, VIPS_META_ICC_NAME, &data, &len)) {
		vips_error_clear();
		return FALSE;
	}
	return silo_icc_is_srgb((const unsigned char *) data, len);
}

// Returns in's pixels as an image held in memory, computed on the calling
// thread. vips_image_copy_memory gives the same pixels but computes them in
// libvips' thread pool, whose threads outlive the call and are shared: a
// thread started for a low-priority encode would keep its priority and then
// work on someone else's image. Returns NULL on failure.
static VipsImage *silo_to_memory(VipsImage *in) {
	VipsImage *out;
	VipsRegion *region = NULL;
	int y;

	if (in->dtype == VIPS_IMAGE_SETBUF || in->dtype == VIPS_IMAGE_SETBUF_FOREIGN) {
		g_object_ref(in);
		return in;
	}
	out = vips_image_new_memory();
	if (vips_image_pipelinev(out, VIPS_DEMAND_STYLE_ANY, in, NULL) || vips_image_write_prepare(out)) {
		goto fail;
	}
	region = vips_region_new(in);
	for (y = 0; y < in->Ysize; y += SILO_STRIP) {
		VipsRect strip = {0, y, in->Xsize, VIPS_MIN(SILO_STRIP, in->Ysize - y)};
		int row;
		if (vips_region_prepare(region, &strip)) {
			goto fail;
		}
		for (row = y; row < y + strip.height; row++) {
			memcpy(VIPS_IMAGE_ADDR(out, 0, row), VIPS_REGION_ADDR(region, 0, row), VIPS_IMAGE_SIZEOF_LINE(in));
		}
	}
	g_object_unref(region);
	// Every row is read, so the loader can drop its buffers, as
	// vips_image_write lets it.
	vips_image_minimise_all(in);
	return out;
fail:
	if (region) {
		g_object_unref(region);
	}
	g_object_unref(out);
	return NULL;
}

// Decodes buf once, in one sequential pass, into an 8-bit sRGB image held
// in memory and turned upright by its EXIF orientation. The embedded ICC
// profile is applied to the image as stored, a grey one while the image
// still has one channel; without a usable one the image is converted from
// its color space. Returns NULL on failure, with the reason in libvips'
// error buffer. Nothing returned refers to buf.
static VipsImage *silo_ladder_decode(void *buf, size_t len) {
	VipsImage *context = vips_image_new();
	VipsImage **t = (VipsImage **) vips_object_local_array(VIPS_OBJECT(context), 6);
	VipsImage *in = NULL;
	VipsImage *out = NULL;
	int orientation = 1;

	if (!(t[0] = vips_image_new_from_buffer(buf, len, "", "access", VIPS_ACCESS_SEQUENTIAL, NULL))) {
		goto done;
	}
	in = t[0];
	if (vips_image_get_typeof(in, VIPS_META_ORIENTATION) &&
		vips_image_get_int(in, VIPS_META_ORIENTATION, &orientation)) {
		orientation = 1;
	}
	if (vips_image_get_typeof(in, VIPS_META_ICC_NAME) && !silo_profile_is_srgb(in)) {
		if (vips_icc_transform(in, &t[1], "srgb", "embedded", TRUE, NULL)) {
			vips_error_clear();
		} else {
			in = t[1];
		}
	}
	if (in == t[0] && vips_colourspace_issupported(in)) {
		if (vips_colourspace(in, &t[1], VIPS_INTERPRETATION_sRGB, NULL)) {
			goto done;
		}
		in = t[1];
	}
	if (in->BandFmt != VIPS_FORMAT_UCHAR) {
		if (vips_cast_uchar(in, &t[2], NULL)) {
			goto done;
		}
		in = t[2];
	}
	if (!(t[3] = silo_to_memory(in))) {
		goto done;
	}
	in = t[3];
	if (orientation >= 2 && orientation <= 8) {
		// The decoded copy reads in any order, which a turn needs.
		if (vips_autorot(in, &t[4], NULL) || !(t[5] = silo_to_memory(t[4]))) {
			goto done;
		}
		in = t[5];
	}
	out = in;
	g_object_ref(out);
done:
	g_object_unref(context);
	return out;
}

// Resizes in, an image from silo_ladder_decode or this function, to exactly
// width x height, and returns the result held in memory. An image with alpha
// is resized premultiplied, so transparent pixels do not bleed their color
// into the edges they border. Returns NULL on failure.
static VipsImage *silo_ladder_resize(VipsImage *in, int width, int height) {
	VipsImage *context = vips_image_new();
	VipsImage **t = (VipsImage **) vips_object_local_array(VIPS_OBJECT(context), 4);
	VipsImage *x = in;
	VipsImage *out = NULL;
	double hscale = (double) width / in->Xsize;
	double vscale = (double) height / in->Ysize;
	gboolean alpha = vips_image_hasalpha(in);

	if (alpha) {
		if (vips_premultiply(x, &t[0], NULL)) {
			goto done;
		}
		x = t[0];
	}
	if (vips_resize(x, &t[1], hscale, "vscale", vscale, NULL)) {
		goto done;
	}
	x = t[1];
	if (alpha) {
		if (vips_unpremultiply(x, &t[2], NULL) || vips_cast_uchar(t[2], &t[3], NULL)) {
			goto done;
		}
		x = t[3];
	}
	if (x->Xsize != width || x->Ysize != height) {
		vips_error("silo_ladder_resize", "resized to %dx%d, want %dx%d", x->Xsize, x->Ysize, width, height);
		goto done;
	}
	out = silo_to_memory(x);
done:
	g_object_unref(context);
	return out;
}

// Encodes in, an 8-bit sRGB image held in memory (from silo_ladder_decode or
// silo_ladder_resize), as a lossy WebP at quality 82 with the rest of
// libvips' webpsave settings at effort 0, which is libwebp's default
// configuration at method 0 with a lossless alpha plane. libwebp reads in's
// pixels where they are, and the file it writes carries no metadata. A grey
// image is turned sRGB first. Returns no data on failure, with the reason in
// libvips' error buffer; the data returned is libwebp's, freed with WebPFree.
static silo_blob silo_ladder_webp(VipsImage *in) {
	silo_blob out = {NULL, 0};
	VipsImage *context = vips_image_new();
	VipsImage **t = (VipsImage **) vips_object_local_array(VIPS_OBJECT(context), 2);
	VipsImage *x = in;
	WebPConfig config;
	WebPPicture pic;
	WebPMemoryWriter writer;
	int ok;

	if (x->Bands < 3) {
		if (vips_colourspace(x, &t[0], VIPS_INTERPRETATION_sRGB, NULL) ||
			!(t[1] = silo_to_memory(t[0]))) {
			goto done;
		}
		x = t[1];
	}
	if ((x->Bands != 3 && x->Bands != 4) || x->BandFmt != VIPS_FORMAT_UCHAR) {
		vips_error("silo_ladder_webp", "a %d-band image is not 8-bit RGB or RGBA", x->Bands);
		goto done;
	}
	if (vips_image_wio_input(x)) {
		goto done;
	}
	if (!WebPConfigInit(&config)) {
		vips_error("silo_ladder_webp", "libwebp version mismatch");
		goto done;
	}
	config.quality = 82;
	config.method = 0;
	if (!WebPValidateConfig(&config) || !WebPPictureInit(&pic)) {
		vips_error("silo_ladder_webp", "invalid libwebp configuration");
		goto done;
	}
	// YUV straight from the RGB rows, with no ARGB copy in between.
	pic.use_argb = 0;
	pic.width = x->Xsize;
	pic.height = x->Ysize;
	WebPMemoryWriterInit(&writer);
	pic.writer = WebPMemoryWrite;
	pic.custom_ptr = &writer;
	if (x->Bands == 4) {
		ok = WebPPictureImportRGBA(&pic, (const uint8_t *) VIPS_IMAGE_ADDR(x, 0, 0), (int) VIPS_IMAGE_SIZEOF_LINE(x));
	} else {
		ok = WebPPictureImportRGB(&pic, (const uint8_t *) VIPS_IMAGE_ADDR(x, 0, 0), (int) VIPS_IMAGE_SIZEOF_LINE(x));
	}
	if (ok) {
		ok = WebPEncode(&config, &pic);
	}
	if (ok) {
		out.data = writer.mem;
		out.len = writer.size;
	} else {
		vips_error("silo_ladder_webp", "libwebp failed with error %d", pic.error_code);
		WebPMemoryWriterClear(&writer);
	}
	WebPPictureFree(&pic);
done:
	g_object_unref(context);
	return out;
}

// Returns in's pixels as 8-bit RGBA, not premultiplied, row by row. in is
// sRGB, from silo_ladder_decode or silo_ladder_resize. Returns no data on
// failure.
static silo_blob silo_ladder_rgba(VipsImage *in) {
	VipsImage *srgb = NULL;
	VipsImage *pixels = NULL;
	silo_blob out = {NULL, 0};
	const VipsPel *from;
	VipsPel *to;
	size_t i, count;

	if (in->Bands < 3 && vips_colourspace(in, &srgb, VIPS_INTERPRETATION_sRGB, NULL)) {
		goto done;
	}
	if (!(pixels = silo_to_memory(srgb ? srgb : in))) {
		goto done;
	}
	if ((pixels->Bands != 3 && pixels->Bands != 4) || pixels->BandFmt != VIPS_FORMAT_UCHAR) {
		vips_error("silo_ladder_rgba", "a %d-band image is not RGBA", pixels->Bands);
		goto done;
	}
	count = VIPS_IMAGE_N_PELS(pixels);
	if (!(out.data = g_try_malloc(4 * count))) {
		vips_error("silo_ladder_rgba", "out of memory for %zu pixels", count);
		goto done;
	}
	out.len = 4 * count;
	from = VIPS_IMAGE_ADDR(pixels, 0, 0);
	to = out.data;
	// vips_bandjoin_const1 would use the thread pool (silo_to_memory).
	for (i = 0; i < count; i++) {
		to[0] = from[0];
		to[1] = from[1];
		to[2] = from[2];
		to[3] = pixels->Bands == 4 ? from[3] : 255;
		from += pixels->Bands;
		to += 4;
	}
done:
	if (srgb) {
		g_object_unref(srgb);
	}
	if (pixels) {
		g_object_unref(pixels);
	}
	return out;
}

static int silo_image_width(VipsImage *in) { return in->Xsize; }
static int silo_image_height(VipsImage *in) { return in->Ysize; }
*/
import "C" //nolint:gocritic // cgo imports unsafe under its own alias

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"image"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"unsafe" //nolint:gocritic // also imported by cgo under its own alias

	"go.n16f.net/thumbhash"
	"golang.org/x/sync/semaphore"
)

// The ladder's WebP settings (silo_ladder_webp): libwebp spent nearly all of
// the ladder's CPU at libvips' defaults (effort 4) and the quality of 90 this
// package used before. On real posters, backdrops and logos, effort 0 at
// quality 82 encoded about 3.8 times faster, wrote 25% fewer bytes, and
// scored an SSIM of 0.980 against the resized source where the old settings
// scored 0.991. Handing libvips' pixels to libwebp directly writes the same
// bytes as webpsave did, without its copy of the picture. Turning off
// spatial noise shaping, segments or the loop filter saved no CPU at
// method 0 and wrote about 20% more bytes, and the resize kernels cheaper
// than Lanczos 3 ran slower in libvips.

// vipsImage is a decoded image held in libvips' memory, outside the Go heap,
// shared by reference count: whoever holds a reference calls release once,
// and the last release frees the pixels. The ladder frees each image as soon
// as nothing it still has to make reads from it.
type vipsImage struct {
	ptr  *C.VipsImage
	refs atomic.Int32
}

func newVipsImage(ptr *C.VipsImage) *vipsImage {
	img := &vipsImage{ptr: ptr}
	img.refs.Store(1)
	return img
}

func (img *vipsImage) width() int  { return int(C.silo_image_width(img.ptr)) }
func (img *vipsImage) height() int { return int(C.silo_image_height(img.ptr)) }

// retain adds a reference and returns img.
func (img *vipsImage) retain() *vipsImage {
	img.refs.Add(1)
	return img
}

// release drops a reference, freeing the pixels with the last one.
func (img *vipsImage) release() {
	if img.refs.Add(-1) == 0 {
		C.g_object_unref(C.gpointer(img.ptr))
		img.ptr = nil
	}
}

// iccIsSRGB reports whether profile is the standard sRGB ICC profile, which
// the decode does not convert from (silo_icc_is_srgb).
func iccIsSRGB(profile []byte) bool {
	if len(profile) == 0 {
		return false
	}
	return C.silo_icc_is_srgb((*C.uchar)(unsafe.Pointer(&profile[0])), C.size_t(len(profile))) != 0
}

// decodeUpright decodes data once into an upright 8-bit sRGB image in memory
// (silo_ladder_decode). Call it inside a reservation for data. A failure is
// the encoder's or the pixel data's; see SourceUnusable.
func decodeUpright(data []byte) (*vipsImage, error) {
	ptr := C.silo_ladder_decode(unsafe.Pointer(&data[0]), C.size_t(len(data)))
	if ptr == nil {
		return nil, fmt.Errorf("imageutil: decode: %s", takeVipsError())
	}
	return newVipsImage(ptr), nil
}

// webpUsesThreadPool reports whether libvips decodes WebP in its thread pool.
// Before 8.19 it did not mark its WebP loader as sequential, and reads such a
// source whole in the pool.
func webpUsesThreadPool() bool {
	major, minor, _ := vipsVectorState()
	return major < 8 || major == 8 && minor < 19
}

// decodeUprightOffThread is decodeUpright on another goroutine's thread, so the
// threads it leaves in libvips' pool do not have the caller's priority.
func decodeUprightOffThread(data []byte) (*vipsImage, error) {
	type result struct {
		img *vipsImage
		err error
	}
	done := make(chan result, 1)
	go func() {
		img, err := decodeUpright(data)
		done <- result{img, err}
	}()
	r := <-done
	return r.img, r.err
}

// resized returns a reference to img resized to exactly width×height: img
// itself when it already has that size.
func (img *vipsImage) resized(width, height int) (*vipsImage, error) {
	if img.width() == width && img.height() == height {
		return img.retain(), nil
	}
	ptr := C.silo_ladder_resize(img.ptr, C.int(width), C.int(height))
	if ptr == nil {
		return nil, fmt.Errorf("resize to %dx%d: %s", width, height, takeVipsError())
	}
	return newVipsImage(ptr), nil
}

// takeBlob copies a libvips-allocated buffer into the Go heap and frees it.
func takeBlob(blob C.silo_blob) []byte {
	defer C.g_free(C.gpointer(blob.data))
	return C.GoBytes(blob.data, C.int(blob.len))
}

// webp encodes img with the ladder's WebP settings.
func (img *vipsImage) webp() ([]byte, error) {
	blob := C.silo_ladder_webp(img.ptr)
	if blob.data == nil {
		return nil, fmt.Errorf("encode webp: %s", takeVipsError())
	}
	defer C.WebPFree(blob.data)
	return C.GoBytes(blob.data, C.int(blob.len)), nil
}

// thumbhash hashes img after fitting it within thumbhashSourceDimension.
func (img *vipsImage) thumbhash() (string, error) {
	small, err := img.resized(fitDimensions(img.width(), img.height(), thumbhashSourceDimension))
	if err != nil {
		return "", fmt.Errorf("imageutil: thumbhash: %w", err)
	}
	defer small.release()
	raster, err := small.rgba()
	if err != nil {
		return "", fmt.Errorf("imageutil: thumbhash: %w", err)
	}
	return base64.StdEncoding.EncodeToString(thumbhash.EncodeImage(raster)), nil
}

// rgba copies img's pixels into the Go heap as 8-bit RGBA.
func (img *vipsImage) rgba() (*image.NRGBA, error) {
	width, height := img.width(), img.height()
	blob := C.silo_ladder_rgba(img.ptr)
	if blob.data == nil {
		return nil, fmt.Errorf("read pixels: %s", takeVipsError())
	}
	pix := takeBlob(blob)
	if len(pix) != 4*width*height {
		return nil, fmt.Errorf("read pixels: got %d bytes of RGBA for %dx%d", len(pix), width, height)
	}
	return &image.NRGBA{Pix: pix, Stride: 4 * width, Rect: image.Rect(0, 0, width, height)}, nil
}

// fitDimensions returns width×height scaled to fit within maxDim on its
// longest edge, keeping the aspect ratio, or unchanged when it already fits.
func fitDimensions(width, height, maxDim int) (int, int) {
	if width <= maxDim && height <= maxDim {
		return width, height
	}
	if width >= height {
		return maxDim, scaledEdge(height, maxDim, width)
	}
	return scaledEdge(width, maxDim, height), maxDim
}

// widthDimensions returns width×height scaled to targetWidth, or unchanged
// when it is no wider: a rung never upscales. A width that is not positive
// leaves the size unchanged too.
func widthDimensions(width, height, targetWidth int) (int, int) {
	if targetWidth <= 0 || width <= targetWidth {
		return width, height
	}
	return targetWidth, scaledEdge(height, targetWidth, width)
}

// scaledEdge is edge×num/den rounded to the nearest pixel, at least 1.
func scaledEdge(edge, num, den int) int {
	return max(int((int64(edge)*int64(num)*2+int64(den))/(int64(den)*2)), 1)
}

// GenerateVariantsWithThumbhash is GenerateVariants plus the source's
// thumbhash, from one decode. The source is decoded once, turned upright and
// converted to sRGB. The original and the rungs are then made largest first,
// each resized from the one before it when that is large enough, else from
// the source, and the thumbhash from the smallest. Pixels stay in libvips'
// memory between steps, so nothing is decoded twice or re-encoded lossily on
// the way down, and each image is freed once nothing left to make needs it.
func GenerateVariantsWithThumbhash(data []byte, widths []int) (*VariantResult, string, error) {
	return generateLadder(data, widths, true, false)
}

// GenerateVariantsOnThread is GenerateVariantsWithThumbhash with its work on the
// calling goroutine, so a caller that lowered the priority of its thread keeps
// the work at that priority, apart from the decode of a WebP source before
// libvips 8.19 (webpUsesThreadPool). It never uses an idle core as well, and
// starts no thread that outlives it: libwebp may decode a WebP source with a
// second one, which has the caller's priority too. data must be a format
// NeedsRasterizing does not name.
func GenerateVariantsOnThread(data []byte, widths []int) (*VariantResult, string, error) {
	return generateLadder(data, widths, true, true)
}

// activeLadders counts the ladders running now, and spareEncodeCPUs the
// encodes a ladder has handed to other goroutines. A ladder running alone
// (an upload, an immediate artwork job) encodes its variants on up to all but
// one of the idle cores. When several run at once, as in the artwork worker
// pool, each encodes one variant at a time on its own goroutine, so the pool
// alone sets how many cores work, and each ladder holds one picture's encode
// at a time instead of all of them. libvips itself stays on one thread per
// operation.
var (
	activeLadders   atomic.Int32
	spareEncodeCPUs = sync.OnceValue(func() *semaphore.Weighted {
		return semaphore.NewWeighted(int64(max(runtime.GOMAXPROCS(0)-1, 0)))
	})
)

// ladderEncodes collects a ladder's encoded variants in order.
type ladderEncodes struct {
	oneThread bool // encode on the calling goroutine only
	variants  []Variant
	// sameAs[i] is the index of the earlier variant whose bytes variant i
	// copies, or -1.
	sameAs []int
	wg     sync.WaitGroup
	mu     sync.Mutex
	err    error
}

// add encodes img as variant key, on a spare core when the ladder runs alone
// and one is free (activeLadders). It takes its own reference to img for the
// encode.
func (e *ladderEncodes) add(key string, img *vipsImage, errFormat string) {
	e.mu.Lock()
	idx := len(e.variants)
	e.variants = append(e.variants, Variant{Key: key})
	e.sameAs = append(e.sameAs, -1)
	e.mu.Unlock()
	img.retain()
	encode := func() {
		defer img.release()
		out, err := img.webp()
		e.mu.Lock()
		defer e.mu.Unlock()
		if err != nil {
			if e.err == nil {
				e.err = fmt.Errorf(errFormat, err)
			}
			return
		}
		e.variants[idx].Data = out
	}
	spare := spareEncodeCPUs()
	if e.oneThread || activeLadders.Load() > 1 || !spare.TryAcquire(1) {
		encode()
		return
	}
	e.wg.Go(func() {
		defer spare.Release(1)
		encode()
	})
}

// addCopy adds variant key with the bytes of the variant before it.
func (e *ladderEncodes) addCopy(key string) {
	e.mu.Lock()
	e.variants = append(e.variants, Variant{Key: key})
	e.sameAs = append(e.sameAs, len(e.variants)-2)
	e.mu.Unlock()
}

// wait waits for the encodes, then fills in the copies, each with its own
// buffer.
func (e *ladderEncodes) wait() ([]Variant, error) {
	e.wg.Wait()
	if e.err != nil {
		return nil, e.err
	}
	for i, from := range e.sameAs {
		if from >= 0 {
			e.variants[i].Data = bytes.Clone(e.variants[from].Data)
		}
	}
	return e.variants, nil
}

// generateLadder is GenerateVariantsWithThumbhash, without the thumbhash
// unless withThumbhash. oneThread keeps all of the work on the calling
// goroutine.
func generateLadder(data []byte, widths []int, withThumbhash, oneThread bool) (*VariantResult, string, error) {
	meta, err := readHeader(data)
	if err != nil {
		return nil, "", err
	}
	release, err := decodes().reserve(meta.Size)
	if err != nil {
		return nil, "", err
	}
	defer release()

	activeLadders.Add(1)
	defer activeLadders.Add(-1)

	decode := decodeUpright
	if oneThread && meta.Type == "webp" && webpUsesThreadPool() {
		decode = decodeUprightOffThread
	}
	base, err := decode(data)
	if err != nil {
		return nil, "", err
	}
	encodes := &ladderEncodes{oneThread: oneThread, variants: make([]Variant, 0, len(widths)+1)}
	// last is the image the latest variant was made from, and smallest the
	// smallest made so far, which the thumbhash is taken from. Every
	// reference is dropped on every return; the encodes hold their own.
	var last, smallest *vipsImage
	defer func() {
		for _, img := range []*vipsImage{base, last, smallest} {
			if img != nil {
				img.release()
			}
		}
		encodes.wg.Wait()
	}()
	sourceWidth, sourceHeight := base.width(), base.height()

	// Original: re-encoded and capped, so cached originals do not keep
	// oversized source dimensions.
	previousWidth, previousHeight := fitDimensions(sourceWidth, sourceHeight, MaxCachedOriginalDimension)
	last, err = base.resized(previousWidth, previousHeight)
	if err != nil {
		return nil, "", fmt.Errorf("imageutil: encode original: %w", err)
	}
	encodes.add("original", last, "imageutil: encode original: %w")
	smallest = last.retain()

	sorted := slices.Clone(widths)
	slices.Sort(sorted)
	slices.Reverse(sorted)
	// Every rung is resized from the image made before it, unless that one
	// is smaller in either dimension: a capped tall original narrower than a
	// rung, or a smaller rung before a width that is not positive, which
	// keeps the source's size. Such a rung is resized from the source, which
	// is kept past the original only when a rung needs it.
	keepBase := false
	fromWidth, fromHeight := previousWidth, previousHeight
	for _, w := range sorted {
		width, height := widthDimensions(sourceWidth, sourceHeight, w)
		if width == fromWidth && height == fromHeight {
			continue
		}
		if width > fromWidth || height > fromHeight {
			keepBase = true
			break
		}
		fromWidth, fromHeight = width, height
	}
	if !keepBase {
		base.release()
		base = nil
	}

	for _, w := range sorted {
		key := fmt.Sprintf("w%d", w)
		width, height := widthDimensions(sourceWidth, sourceHeight, w)
		if width == previousWidth && height == previousHeight {
			encodes.addCopy(key)
			continue
		}
		from := last
		if from.width() < width || from.height() < height {
			from = base
		}
		rung, err := from.resized(width, height)
		if err != nil {
			return nil, "", fmt.Errorf("imageutil: resize to %s: %w", key, err)
		}
		last.release()
		last = rung
		if width*height < smallest.width()*smallest.height() {
			smallest.release()
			smallest = rung.retain()
		}
		encodes.add(key, rung, "imageutil: resize to "+key+": %w")
		previousWidth, previousHeight = width, height
	}

	var hash string
	if withThumbhash {
		hash, err = smallest.thumbhash()
	}
	variants, encodeErr := encodes.wait()
	if encodeErr != nil {
		return nil, "", encodeErr
	}
	if err != nil {
		return nil, "", err
	}
	return &VariantResult{Variants: variants, Ext: ".webp"}, hash, nil
}
