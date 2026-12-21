//go:build !silo_node

package imageutil

/*
#cgo pkg-config: vips
#include <vips/vips.h>
#include <vips/vector.h>

typedef struct {
	void *data;
	size_t len;
	int width;
	int height;
} silo_upright;

// Turns an image upright by its EXIF orientation, converts it to sRGB with
// its embedded ICC profile, or from its color space when it has none or
// libvips cannot use it, and encodes it as an uncompressed PNG without
// metadata. The profile is applied to the image as stored, a grey one while
// the image still has one channel. Returns no data on failure, with the
// reason in libvips' error buffer.
static silo_upright silo_vips_upright_srgb(void *buf, size_t len) {
	silo_upright out = {NULL, 0, 0, 0};
	VipsImage *context = vips_image_new();
	VipsImage **t = (VipsImage **) vips_object_local_array(VIPS_OBJECT(context), 3);
	VipsImage *srgb = NULL;
	if (!(t[0] = vips_image_new_from_buffer(buf, len, "", NULL)) ||
		vips_autorot(t[0], &t[1], NULL)) {
		g_object_unref(context);
		return out;
	}
	srgb = t[1];
	if (vips_image_get_typeof(t[1], VIPS_META_ICC_NAME)) {
		if (vips_icc_transform(t[1], &t[2], "srgb", "embedded", TRUE, NULL)) {
			vips_error_clear();
		} else {
			srgb = t[2];
		}
	}
	if (srgb == t[1] && vips_colourspace_issupported(t[1])) {
		if (vips_colourspace(t[1], &t[2], VIPS_INTERPRETATION_sRGB, NULL)) {
			g_object_unref(context);
			return out;
		}
		srgb = t[2];
	}
	if (vips_pngsave_buffer(srgb, &out.data, &out.len,
			"compression", 0, "filter", VIPS_FOREIGN_PNG_FILTER_NONE, "strip", TRUE, NULL)) {
		out.data = NULL;
		out.len = 0;
	} else {
		out.width = vips_image_get_width(srgb);
		out.height = vips_image_get_height(srgb);
	}
	g_object_unref(context);
	return out;
}

// Decodes every pixel of an image, in one sequential pass. Returns non-zero
// on failure, with the reason in libvips' error buffer.
static int silo_vips_decode_all(void *buf, size_t len) {
	double mean;
	VipsImage *image = vips_image_new_from_buffer(buf, len, "", "access", VIPS_ACCESS_SEQUENTIAL, NULL);
	if (!image) {
		return -1;
	}
	int result = vips_avg(image, &mean, NULL);
	g_object_unref(image);
	return result;
}
*/
import "C" //nolint:gocritic // cgo imports unsafe under its own alias

import (
	"fmt"
	"unsafe" //nolint:gocritic // also imported by cgo under its own alias

	"github.com/h2non/bimg"
)

// Query the loaded library, which can be newer than the build headers.
func vipsVectorState() (major, minor int, enabled bool) {
	return int(C.vips_version(0)), int(C.vips_version(1)), C.vips_vector_isenabled() != 0
}

// uprightSRGB returns an uncompressed 8-bit PNG copy of data that libvips has
// turned upright by its EXIF orientation and converted to sRGB, and its size.
// The copy stays in libvips' memory, outside the Go heap, like the decodes the
// budget charges for, until free is called. A source whose pixel data libvips
// cannot decode wraps ErrInvalidImage, as decodeAll does.
func uprightSRGB(data []byte) (upright []byte, size bimg.ImageSize, free func(), err error) {
	out := C.silo_vips_upright_srgb(unsafe.Pointer(&data[0]), C.size_t(len(data)))
	if out.data == nil {
		return nil, size, nil, fmt.Errorf("%w: turning it upright failed: %s", ErrInvalidImage, takeVipsError())
	}
	upright = unsafe.Slice((*byte)(out.data), int(out.len))
	size = bimg.ImageSize{Width: int(out.width), Height: int(out.height)}
	return upright, size, func() { C.g_free(C.gpointer(out.data)) }, nil
}

// decodeAll decodes every pixel of data with libvips, which reads only the
// header in Size and Metadata. Call it inside a reservation for data.
func decodeAll(data []byte) error {
	if C.silo_vips_decode_all(unsafe.Pointer(&data[0]), C.size_t(len(data))) != 0 {
		return fmt.Errorf("%w: its pixel data does not decode: %s", ErrInvalidImage, takeVipsError())
	}
	return nil
}
