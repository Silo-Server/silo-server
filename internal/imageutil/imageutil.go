//go:build !silo_node

package imageutil

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"slices"
	"sort"

	"github.com/h2non/bimg"
	"go.n16f.net/thumbhash"
)

const (
	webpQuality              = 90
	posterCropQuality        = 95
	thumbhashSourceDimension = 100
)

// libvips threading: bimg's package init pins libvips to a single thread per
// operation (vips_concurrency_set(1)) unless VIPS_CONCURRENCY is set in the
// environment. Every caller in Silo runs encodes from its own worker pool, so
// that pool is the only source of parallelism and the pools are sized per
// CPU core; see tasks.imageCacheWorkerCount. Do not raise VIPS_CONCURRENCY
// in deployments without lowering those pools, or the host oversubscribes.

// libvips operation cache: bimg's package init lets libvips keep up to 500
// finished operations, trimmed only once libvips' tracked memory passes
// 100 MB, to answer a repeat of the same operation. A Silo encode can never
// be one. libvips keys a buffer load on the blob it wraps around the bytes,
// which is new on every call, so even a second load of the same source (the
// next rung of an artwork ladder) misses, and every later operation keys on
// the image that load produced. The cache only kept decoded images alive
// outside the Go heap, where GOGC and GOMEMLIMIT cannot reclaim them. Turn it
// off. bimg's init runs before this package's, so these settings win.
func init() {
	bimg.VipsCacheSetMax(0)
	bimg.VipsCacheSetMaxMem(0)
}

// outputProfile is libvips' built-in sRGB profile, the color space of every
// image this package writes.
const outputProfile = "srgb"

// process encodes data with opts after converting it to sRGB. Every encode
// strips metadata, embedded ICC profile included, so a source tagged with
// another profile (Adobe RGB, Display P3) is converted from it first or it
// would be read as sRGB and look washed out. libvips converts only a source
// with a profile, and ignores a corrupt profile or one that does not match
// the image's bands. A source with a grey profile has been converted already
// (prepareSource).
func process(data []byte, opts bimg.Options) ([]byte, error) {
	opts.OutputICC = outputProfile
	return bimg.NewImage(data).Process(opts)
}

// maxGoDecodePixels bounds the raster this package lets the standard library
// allocate, in PixelDataUndecodable and the thumbhash fallback. A
// few-kilobyte file can declare large dimensions, and image.Decode allocates
// the whole raster before it reads the pixel data. At 4 megapixels that is
// 32 MB for a 16-bit PNG, and about twice that for an interlaced one, whose
// passes are decoded into separate images.
const maxGoDecodePixels = 4_000_000

// PixelDataUndecodable reports whether data is a JPEG or PNG whose header
// reads but whose pixel data does not decode. libvips reads only the header in
// Size, so such a file first fails inside Process, where the error looks like
// an encoder failure. Callers reach it through SourceUnusable after
// processing fails, to tell damaged input from a server fault. Other formats, including those other
// packages register with image, sources above maxGoDecodePixels, and
// features the standard library does not support report false.
func PixelDataUndecodable(data []byte) bool {
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || (format != "jpeg" && format != "png") ||
		int64(cfg.Width)*int64(cfg.Height) > maxGoDecodePixels {
		return false
	}
	_, _, err = image.Decode(bytes.NewReader(data))
	var jpegUnsupported jpeg.UnsupportedError
	var pngUnsupported png.UnsupportedError
	return err != nil && !errors.As(err, &jpegUnsupported) && !errors.As(err, &pngUnsupported)
}

// SourceUnusable reports whether err, from processing data, is the source's
// fault and not the server's: it wraps ErrInvalidImage, or the pixel data
// does not decode (PixelDataUndecodable). ErrBusy is never the source's
// fault, and is answered before the pixel data is decoded, so a request the
// budget turned away does not go on to decode outside it.
func SourceUnusable(err error, data []byte) bool {
	if errors.Is(err, ErrInvalidImage) {
		return true
	}
	return !errors.Is(err, ErrBusy) && PixelDataUndecodable(data)
}

// GenerateVariants produces WebP variants of the source image at the requested
// widths, plus an "original" re-encoded as WebP. WebP provides better quality
// per byte than JPEG and supports transparency (unlike JPEG). Images narrower
// than a target width are re-encoded without upscaling. All resizes operate on
// the original bytes to avoid compounding quality loss.
func GenerateVariants(data []byte, widths []int) (*VariantResult, error) {
	src, size, release, err := openSource(data)
	if err != nil {
		return nil, err
	}
	defer release()

	variants := make([]Variant, 0, len(widths)+1)

	// Original — re-encode as WebP, strip metadata, and cap very large provider
	// artwork so cached originals do not preserve oversized source dimensions.
	originalOptions := bimg.Options{
		Type:          bimg.WEBP,
		Quality:       webpQuality,
		StripMetadata: true,
	}
	fitWithin(&originalOptions, size, MaxCachedOriginalDimension)
	original, err := process(src, originalOptions)
	if err != nil {
		return nil, fmt.Errorf("imageutil: encode original: %w", err)
	}
	variants = append(variants, Variant{Key: "original", Data: original})

	// Sort widths descending (largest first).
	sorted := slices.Clone(widths)
	slices.Sort(sorted)
	slices.Reverse(sorted)

	previousWidth, previousHeight := originalOptions.Width, originalOptions.Height
	previousOutput := original
	for _, w := range sorted {
		opts := bimg.Options{
			Type:          bimg.WEBP,
			Quality:       webpQuality,
			StripMetadata: true,
		}
		if size.Width > w {
			opts.Width = w
		}
		var out []byte
		if opts.Width == previousWidth && opts.Height == previousHeight {
			// Equivalent encodes share the work, while each variant retains its
			// own buffer. Compare both dimensions: tall originals may be capped.
			out = bytes.Clone(previousOutput)
		} else {
			out, err = process(src, opts)
			if err != nil {
				return nil, fmt.Errorf("imageutil: resize to w%d: %w", w, err)
			}
		}
		previousWidth, previousHeight, previousOutput = opts.Width, opts.Height, out
		variants = append(variants, Variant{Key: fmt.Sprintf("w%d", w), Data: out})
	}

	return &VariantResult{Variants: variants, Ext: ".webp"}, nil
}

// CheckImage reports whether data is an image an upload would accept as
// a source: a header libvips reads, a size this node accepts (decodeBudget),
// and, for a JPEG or PNG, pixel data that decodes (PixelDataUndecodable). A
// file failing it wraps ErrInvalidImage.
func CheckImage(data []byte) error {
	size, err := bimg.NewImage(data).Size()
	if err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidImage, err)
	}
	if err := checkFormat(data); err != nil {
		return err
	}
	if err := decodes().accepts(size); err != nil {
		return err
	}
	if PixelDataUndecodable(data) {
		return fmt.Errorf("%w: its pixel data does not decode", ErrInvalidImage)
	}
	return nil
}

// EncodeWebPWidth re-encodes the source image as a single WebP no wider than
// width, with metadata stripped. It is the "w<width>" rung of GenerateVariants
// for callers that store that one variant and no original. Narrower sources
// keep their width.
func EncodeWebPWidth(data []byte, width int) ([]byte, error) {
	src, size, release, err := openSource(data)
	if err != nil {
		return nil, err
	}
	defer release()
	opts := bimg.Options{
		Type:          bimg.WEBP,
		Quality:       webpQuality,
		StripMetadata: true,
	}
	if size.Width > width {
		opts.Width = width
	}
	out, err := process(src, opts)
	if err != nil {
		return nil, fmt.Errorf("imageutil: resize to w%d: %w", width, err)
	}
	return out, nil
}

// Rasterize renders an SVG, HEIF or AVIF source to a PNG no larger than
// MaxCachedOriginalDimension on its longest edge, which the other functions
// here then accept. They refuse those formats themselves; see checkFormat.
// An SVG is drawn at exactly that size; see rasterizeSVG.
// Call it only for a source the operator chose, such as a metadata
// provider's artwork or a cover in a library folder: the budget charges the
// source for its declared size, which these formats can exceed many times.
func Rasterize(data []byte) ([]byte, error) {
	return RasterizeWithin(data, MaxCachedOriginalDimension)
}

// RasterizeWithin is Rasterize for a smaller result, maxDim on the longest
// edge, for a caller that only shows a small copy.
func RasterizeWithin(data []byte, maxDim int) ([]byte, error) {
	if !NeedsRasterizing(data) {
		return nil, fmt.Errorf("%w: not an SVG, HEIF or AVIF", ErrInvalidImage)
	}
	maxDim = min(max(maxDim, 1), MaxCachedOriginalDimension)
	if bimg.DetermineImageType(data) == bimg.SVG {
		return rasterizeSVG(data, maxDim)
	}
	size, release, err := reserveHeader(data)
	if err != nil {
		return nil, err
	}
	defer release()
	opts := bimg.Options{Type: bimg.PNG, StripMetadata: true}
	fitWithin(&opts, size, maxDim)
	out, err := process(data, opts)
	if err != nil {
		return nil, fmt.Errorf("imageutil: rasterize: %w", err)
	}
	return out, nil
}

// EncodePNGWithin re-encodes the source image as a PNG that fits within
// maxWidth×maxHeight, keeping its aspect ratio and never upscaling, and
// returns the encoded dimensions. Email uses it: unlike WebP, PNG renders in
// every mail client.
func EncodePNGWithin(data []byte, maxWidth, maxHeight int) (out []byte, width, height int, err error) {
	return encodeWithin(data, bimg.Options{Type: bimg.PNG, StripMetadata: true}, "png", maxWidth, maxHeight)
}

// EncodeWebPWithin is EncodePNGWithin for WebP, with transparency kept. Card
// overlay images use it: one small image per badge, with no variants beside
// it.
func EncodeWebPWithin(data []byte, maxWidth, maxHeight int) (out []byte, width, height int, err error) {
	return encodeWithin(data, bimg.Options{Type: bimg.WEBP, Quality: webpQuality, StripMetadata: true}, "webp", maxWidth, maxHeight)
}

// KeepOrEncodeWebPWithin returns the bytes an upload is stored as and their
// media type. A still JPEG, PNG or WebP that fits within maxWidth×maxHeight
// as drawn is kept byte for byte, metadata included, once its pixel data
// decodes (checkKept). Anything else is re-encoded as EncodeWebPWithin does
// and is image/webp.
func KeepOrEncodeWebPWithin(data []byte, maxWidth, maxHeight int) (out []byte, mediaType string, err error) {
	meta, err := readHeader(data)
	if err != nil {
		return nil, "", err
	}
	if mediaType, ok := keepableType(data, meta, maxWidth, maxHeight); ok {
		if err := checkKept(data, meta.Size); err != nil {
			return nil, "", err
		}
		return data, mediaType, nil
	}
	src, size, release, err := prepareSource(data, meta)
	if err != nil {
		return nil, "", err
	}
	defer release()
	out, _, _, err = encodeSourceWithin(src, size, bimg.Options{Type: bimg.WEBP, Quality: webpQuality, StripMetadata: true}, "webp", maxWidth, maxHeight)
	if err != nil {
		// Pixel data that does not decode is the upload's fault, not the
		// encoder's. Checked only now, while the reservation still holds, so
		// an encode that works decodes once.
		if decodeErr := decodeAll(data); decodeErr != nil {
			return nil, "", decodeErr
		}
		return nil, "", err
	}
	return out, "image/webp", nil
}

// keepableType returns the media type of data, whose header is meta, when
// data is a still JPEG, PNG or WebP that fits within maxWidth×maxHeight after
// EXIF auto-rotation.
func keepableType(data []byte, meta bimg.ImageMetadata, maxWidth, maxHeight int) (string, bool) {
	var still bool
	switch bimg.DetermineImageType(data) {
	case bimg.JPEG:
		still = true
	case bimg.PNG:
		still = !animatedPNG(data)
	case bimg.WEBP:
		still = !animatedWebP(data)
	}
	size := drawnSize(meta)
	if !still || size.Width > maxWidth || size.Height > maxHeight {
		return "", false
	}
	return "image/" + meta.Type, true
}

// checkKept checks an upload stored as uploaded, inside a reservation in the
// decode budget for its stored size: libvips decodes all its pixel data,
// and a JPEG or PNG also passes PixelDataUndecodable, which is stricter about
// damaged data. A failure wraps ErrInvalidImage, or is ErrBusy.
func checkKept(data []byte, size bimg.ImageSize) error {
	release, err := decodes().reserve(size)
	if err != nil {
		return err
	}
	defer release()
	if err := decodeAll(data); err != nil {
		return err
	}
	if PixelDataUndecodable(data) {
		return fmt.Errorf("%w: its pixel data does not decode", ErrInvalidImage)
	}
	return nil
}

// animatedWebP reports whether data is a WebP whose VP8X header, which must
// be its first chunk, sets the animation flag.
func animatedWebP(data []byte) bool {
	return len(data) > 20 && string(data[12:16]) == "VP8X" && data[20]&0x02 != 0
}

// animatedPNG reports whether data is an APNG: a PNG with an acTL chunk,
// which must come before its first IDAT.
func animatedPNG(data []byte) bool {
	for rest := data[min(len(data), 8):]; len(rest) >= 8; {
		switch string(rest[4:8]) {
		case "acTL":
			return true
		case "IDAT":
			return false
		}
		next := 12 + int64(binary.BigEndian.Uint32(rest))
		if next > int64(len(rest)) {
			return false
		}
		rest = rest[next:]
	}
	return false
}

// encodeWithin re-encodes data with opts so it fits within
// maxWidth×maxHeight, never upscaling, and returns the encoded dimensions. A
// source libvips cannot read, or of a size the node does not accept, wraps
// ErrInvalidImage.
func encodeWithin(data []byte, opts bimg.Options, format string, maxWidth, maxHeight int) (out []byte, width, height int, err error) {
	src, size, release, err := openSource(data)
	if err != nil {
		return nil, 0, 0, err
	}
	defer release()
	return encodeSourceWithin(src, size, opts, format, maxWidth, maxHeight)
}

// encodeSourceWithin is encodeWithin for src, from prepareSource, whose size
// as drawn is size.
func encodeSourceWithin(src []byte, size bimg.ImageSize, opts bimg.Options, format string, maxWidth, maxHeight int) (out []byte, width, height int, err error) {
	// Constrain only the binding edge so libvips keeps the aspect ratio.
	if size.Width*maxHeight >= size.Height*maxWidth {
		if size.Width > maxWidth {
			opts.Width = maxWidth
		}
	} else if size.Height > maxHeight {
		opts.Height = maxHeight
	}
	out, err = process(src, opts)
	if err != nil {
		return nil, 0, 0, fmt.Errorf("imageutil: encode %s: %w", format, err)
	}
	outSize, err := bimg.NewImage(out).Size()
	if err != nil {
		return nil, 0, 0, fmt.Errorf("imageutil: read %s size: %w", format, err)
	}
	return out, outSize.Width, outSize.Height, nil
}

// GenerateSquareVariants center-crops the source image to a square and returns
// a square original plus resized square variants, all encoded as WebP. The
// original is capped at MaxCachedOriginalDimension, because libwebp holds the
// whole picture while it encodes.
func GenerateSquareVariants(data []byte, sizes []int) (*VariantResult, error) {
	src, size, release, err := openSource(data)
	if err != nil {
		return nil, err
	}
	defer release()

	squareSize := min(size.Width, size.Height)

	variants := make([]Variant, 0, len(sizes)+1)
	original, err := encodeSquare(src, min(squareSize, MaxCachedOriginalDimension), squareSize)
	if err != nil {
		return nil, fmt.Errorf("imageutil: encode square original: %w", err)
	}
	variants = append(variants, Variant{Key: "original", Data: original})

	sorted := make([]int, len(sizes))
	copy(sorted, sizes)
	sort.Sort(sort.Reverse(sort.IntSlice(sorted)))

	for _, square := range sorted {
		if square <= 0 {
			continue
		}
		out, err := encodeSquare(src, square, squareSize)
		if err != nil {
			return nil, fmt.Errorf("imageutil: resize square to %d: %w", square, err)
		}
		variants = append(variants, Variant{Key: fmt.Sprintf("w%d", square), Data: out})
	}

	return &VariantResult{Variants: variants, Ext: ".webp"}, nil
}

// encodeSquare encodes the centered side×side WebP square of data, whose
// shorter edge is squareSize. libvips scales the source so that edge fills
// the square, then crops, in one pass: no full-resolution intermediate, and
// the crop is taken after EXIF auto-rotation.
func encodeSquare(data []byte, side, squareSize int) ([]byte, error) {
	return process(data, bimg.Options{
		Type:          bimg.WEBP,
		Quality:       webpQuality,
		StripMetadata: true,
		Width:         side,
		Height:        side,
		Crop:          true,
		Enlarge:       squareSize < side,
	})
}

// CropToPoster returns the centered 2:3 portrait crop of data as a JPEG, for
// a poster taken from a video frame. It trims whichever dimension is in
// excess, keeping a landscape frame's full height or a narrower frame's full
// width, and never scales; the poster variants are cut from the crop. The
// frame is already a lossy JPEG, so a high-quality JPEG costs little more,
// and unlike a PNG it decodes with shrink-on-load for each smaller variant.
func CropToPoster(data []byte) ([]byte, error) {
	size, release, err := reserveSource(data)
	if err != nil {
		return nil, err
	}
	defer release()
	width, height := size.Width, size.Height
	if width*3 > height*2 {
		width = height * 2 / 3
	} else {
		height = width * 3 / 2
	}
	if width < 1 || height < 1 {
		return nil, fmt.Errorf("%w: a %dx%d image has no 2:3 crop", ErrInvalidImage, size.Width, size.Height)
	}
	out, err := process(data, bimg.Options{
		Type:          bimg.JPEG,
		Quality:       posterCropQuality,
		StripMetadata: true,
		// The offsets are in the stored orientation, the one Size reports.
		NoAutoRotate: true,
		Left:         (size.Width - width) / 2,
		Top:          (size.Height - height) / 2,
		AreaWidth:    width,
		AreaHeight:   height,
	})
	if err != nil {
		return nil, fmt.Errorf("imageutil: crop to poster: %w", err)
	}
	return out, nil
}

// Thumbhash computes a base64-encoded thumbhash from raw image bytes.
// The image is scaled to max 100x100 before hashing.
//
// The downscale happens in libvips before the Go-side decode, not after:
// decoding a full provider original in Go materializes the whole raster on
// the heap — well over a hundred MiB for a large poster — per concurrent
// caller, while vips shrinks it to thumbhashSourceDimension with
// shrink-on-load and hands Go a raster of a few KiB. The pure-Go decode of
// the raw bytes remains as the fallback for anything vips cannot parse, for
// sources up to maxGoDecodePixels.
//
// Changing this pipeline changes the emitted hash bytes for a given image.
// Stored thumbhashes remain valid placeholders, and the one site that
// compares hashes for equality (ebook scan cover change detection) stores
// the freshly computed hash whenever it re-caches, so a pipeline change
// costs one re-cache per scan-covered ebook and then converges.
func Thumbhash(data []byte) (string, error) {
	img, err := decodeThumbhashSource(data)
	if err != nil {
		return "", err
	}
	scaled := scaleImage(img, thumbhashSourceDimension)
	hashBytes := thumbhash.EncodeImage(scaled)
	return base64.StdEncoding.EncodeToString(hashBytes), nil
}

func decodeThumbhashSource(data []byte) (image.Image, error) {
	normalized, normalizeErr := normalizeThumbhashSource(data)
	if normalizeErr == nil {
		if img, _, err := image.Decode(bytes.NewReader(normalized)); err == nil {
			return img, nil
		}
	}
	if errors.Is(normalizeErr, ErrBusy) {
		return nil, normalizeErr
	}
	img, err := decodeWithinBudget(data)
	if err != nil {
		// Bytes neither libvips nor the standard library can read keep
		// ErrInvalidImage, as GenerateVariants reports them.
		if errors.Is(normalizeErr, ErrInvalidImage) {
			return nil, fmt.Errorf("%w: decode for thumbhash: %w", ErrInvalidImage, err)
		}
		return nil, fmt.Errorf("imageutil: decode for thumbhash: %w", err)
	}
	return img, nil
}

// decodeWithinBudget decodes data with the standard library unless its header
// declares more than maxGoDecodePixels.
func decodeWithinBudget(data []byte) (image.Image, error) {
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	if int64(cfg.Width)*int64(cfg.Height) > maxGoDecodePixels {
		return nil, fmt.Errorf("%dx%d image exceeds %d pixels", cfg.Width, cfg.Height, maxGoDecodePixels)
	}
	img, _, err := image.Decode(bytes.NewReader(data))
	return img, err
}

func normalizeThumbhashSource(data []byte) ([]byte, error) {
	src, size, release, err := openSource(data)
	if err != nil {
		return nil, err
	}
	defer release()
	opts := bimg.Options{
		Type:          bimg.PNG,
		StripMetadata: true,
	}
	fitWithin(&opts, size, thumbhashSourceDimension)
	out, err := process(src, opts)
	if err != nil {
		return nil, fmt.Errorf("imageutil: normalize thumbhash source: %w", err)
	}
	return out, nil
}

func fitWithin(opts *bimg.Options, size bimg.ImageSize, maxDim int) {
	if opts == nil || maxDim <= 0 {
		return
	}
	if size.Width <= maxDim && size.Height <= maxDim {
		return
	}
	if size.Width >= size.Height {
		opts.Width = maxDim
		return
	}
	opts.Height = maxDim
}

// scaleImage scales src so its longest dimension does not exceed maxDim,
// preserving aspect ratio. Uses nearest-neighbour interpolation.
func scaleImage(src image.Image, maxDim int) *image.NRGBA {
	bounds := src.Bounds()
	srcW := bounds.Dx()
	srcH := bounds.Dy()

	scale := 1.0
	if srcW > maxDim || srcH > maxDim {
		scaleW := float64(maxDim) / float64(srcW)
		scaleH := float64(maxDim) / float64(srcH)
		if scaleW < scaleH {
			scale = scaleW
		} else {
			scale = scaleH
		}
	}

	dstW := max(int(float64(srcW)*scale), 1)
	dstH := max(int(float64(srcH)*scale), 1)
	dst := image.NewNRGBA(image.Rect(0, 0, dstW, dstH))

	for y := range dstH {
		srcY := min(int(float64(y)/scale), srcH-1)
		for x := range dstW {
			srcX := min(int(float64(x)/scale), srcW-1)
			r, g, b, a := src.At(bounds.Min.X+srcX, bounds.Min.Y+srcY).RGBA()
			dst.SetNRGBA(x, y, color.NRGBA{
				R: uint8(r >> 8), G: uint8(g >> 8),
				B: uint8(b >> 8), A: uint8(a >> 8),
			})
		}
	}
	return dst
}
