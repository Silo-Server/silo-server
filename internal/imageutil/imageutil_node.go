//go:build silo_node

// The transcode node build (tag silo_node) links no libvips: a node never
// processes images, so every function here fails or reports false.

package imageutil

import (
	"context"
	"errors"
)

// errNodeBuild is what every processing function returns in a node build.
var errNodeBuild = errors.New("imageutil: image processing is not part of a transcode node build")

// NeedsRasterizing reports false in a node build.
func NeedsRasterizing([]byte) bool { return false }

// PixelDataUndecodable reports false in a node build.
func PixelDataUndecodable([]byte) bool { return false }

// SourceUnusable reports false in a node build.
func SourceUnusable(error, []byte) bool { return false }

// GenerateVariants fails in a node build.
func GenerateVariants([]byte, []int) (*VariantResult, error) { return nil, errNodeBuild }

// GenerateVariantsWithThumbhash fails in a node build.
func GenerateVariantsWithThumbhash([]byte, []int) (*VariantResult, string, error) {
	return nil, "", errNodeBuild
}

// GenerateVariantsOnThread fails in a node build.
func GenerateVariantsOnThread([]byte, []int) (*VariantResult, string, error) {
	return nil, "", errNodeBuild
}

// TrimNativeMemory does nothing in a node build, which links no libvips.
func TrimNativeMemory() {}

// CheckImage fails in a node build.
func CheckImage([]byte) error { return errNodeBuild }

// EncodeWebPWidth fails in a node build.
func EncodeWebPWidth([]byte, int) ([]byte, error) { return nil, errNodeBuild }

// Rasterize fails in a node build.
func Rasterize([]byte) ([]byte, error) { return nil, errNodeBuild }

// RasterizeWithin fails in a node build.
func RasterizeWithin([]byte, int) ([]byte, error) { return nil, errNodeBuild }

// EncodePNGWithin fails in a node build.
func EncodePNGWithin([]byte, int, int) (out []byte, width, height int, err error) {
	return nil, 0, 0, errNodeBuild
}

// EncodeWebPWithin fails in a node build.
func EncodeWebPWithin([]byte, int, int) (out []byte, width, height int, err error) {
	return nil, 0, 0, errNodeBuild
}

// KeepOrEncodeWebPWithin fails in a node build.
func KeepOrEncodeWebPWithin([]byte, int, int) (out []byte, mediaType string, err error) {
	return nil, "", errNodeBuild
}

// GenerateSquareVariants fails in a node build.
func GenerateSquareVariants([]byte, []int) (*VariantResult, error) { return nil, errNodeBuild }

// CropToPoster fails in a node build.
func CropToPoster([]byte) ([]byte, error) { return nil, errNodeBuild }

// Thumbhash fails in a node build.
func Thumbhash([]byte) (string, error) { return "", errNodeBuild }

// Reservation has no use in a node build.
type Reservation struct{}

// Reserve fails in a node build.
func Reserve(context.Context, []byte) (*Reservation, error) { return nil, errNodeBuild }

// Release does nothing in a node build.
func (*Reservation) Release() {}

// EncodeWebPLadder fails in a node build.
func (*Reservation) EncodeWebPLadder([]int) ([][]byte, error) { return nil, errNodeBuild }

// ProcessingAvailable is false in a node build: it processes no image.
const ProcessingAvailable = false

// Size fails in a node build.
func Size([]byte) (width, height int, err error) { return 0, 0, errNodeBuild }
