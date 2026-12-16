//go:build !silo_node

package imageutil

import (
	"fmt"

	"github.com/h2non/bimg"
)

// readHeader reads data's header once for every check and size a function
// here needs. A format checkFormat refuses and bytes libvips cannot read wrap
// ErrInvalidImage.
func readHeader(data []byte) (bimg.ImageMetadata, error) {
	if err := checkFormat(data); err != nil {
		return bimg.ImageMetadata{}, err
	}
	meta, err := bimg.NewImage(data).Metadata()
	if err != nil {
		return meta, fmt.Errorf("%w: %w", ErrInvalidImage, err)
	}
	return meta, nil
}

// openSource is readHeader followed by prepareSource.
func openSource(data []byte) (src []byte, size bimg.ImageSize, release func(), err error) {
	meta, err := readHeader(data)
	if err != nil {
		return nil, size, nil, err
	}
	return prepareSource(data, meta)
}

// prepareSource reserves the pixels of data, whose header is meta, in the
// process's decode budget (see reserveSource) and returns the bytes to hand
// bimg, with their size as drawn. They are data itself, unless bimg would
// draw data wrong (drawnWrong). Then they are an 8-bit copy that libvips has
// turned upright and converted to sRGB (uprightSRGB), which bimg cannot get
// wrong, and release frees it too.
func prepareSource(data []byte, meta bimg.ImageMetadata) (src []byte, size bimg.ImageSize, release func(), err error) {
	unreserve, err := decodes().reserve(meta.Size)
	if err != nil {
		return nil, size, nil, err
	}
	if !drawnWrong(meta) {
		return data, meta.Size, unreserve, nil
	}
	upright, size, free, err := uprightSRGB(data)
	if err != nil {
		unreserve()
		return nil, size, nil, err
	}
	return upright, size, func() {
		free()
		unreserve()
	}, nil
}

// drawnWrong reports whether bimg would draw the source meta describes
// wrong. bimg turns a source by its EXIF orientation, then reloads a JPEG or
// WebP it shrinks on load from bytes that lose the turn (a WebP's own,
// which it then stretches to the turned size) or the ICC profile (the turned
// copy of a JPEG). And it applies a profile only after making the image RGB,
// where libvips refuses a grey one.
func drawnWrong(meta bimg.ImageMetadata) bool {
	return (meta.Orientation >= 2 && meta.Orientation <= 8) || (meta.Profile && meta.Channels <= 2)
}

// drawnSize is the size of the source meta describes as drawn, after EXIF
// orientations 5 to 8 turn it a quarter turn.
func drawnSize(meta bimg.ImageMetadata) bimg.ImageSize {
	if meta.Orientation >= 5 && meta.Orientation <= 8 {
		return bimg.ImageSize{Width: meta.Size.Height, Height: meta.Size.Width}
	}
	return meta.Size
}
