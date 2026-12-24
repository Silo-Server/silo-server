//go:build !silo_node

package imageutil

import (
	"errors"
	"testing"

	"github.com/h2non/bimg"
)

// PDF is the untrusted loader bimg reaches whichever ImageMagick libvips links.
func TestUntrustedLoadersAreBlocked(t *testing.T) {
	if !bimg.IsTypeSupported(bimg.PDF) {
		t.Skip("libvips was built without a PDF loader")
	}
	pdf := []byte("%PDF-1.4\n" +
		"1 0 obj<</Type/Catalog/Pages 2 0 R>>endobj\n" +
		"2 0 obj<</Type/Pages/Kids[3 0 R]/Count 1>>endobj\n" +
		"3 0 obj<</Type/Page/Parent 2 0 R/MediaBox[0 0 8 8]>>endobj\n" +
		"trailer<</Root 1 0 R>>\n%%EOF\n")
	_, err := GenerateVariants(pdf, []int{4})
	if !errors.Is(err, ErrInvalidImage) {
		t.Fatalf("err = %v, want ErrInvalidImage", err)
	}
}
