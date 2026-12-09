package imagesize

import (
	"testing"

	"github.com/Silo-Server/silo-server/internal/artworkkey"
)

// Clients choose widths through the slot parameters only; image_size never
// accepts a width.
func TestParseRejectsWidthSizes(t *testing.T) {
	if _, err := Parse(string(Width(500))); err == nil {
		t.Fatal("Parse accepted a width size")
	}
}

// Below the widest rung a width gets a rung at least that wide; only the step
// to the original tolerates a rung that falls short.
func TestVariantForWidth(t *testing.T) {
	for _, tc := range []struct {
		imageType string
		px        int
		want      string
	}{
		{artworkkey.ImagePoster, 300, "w300"},
		{artworkkey.ImagePoster, 352, "w500"},
		{artworkkey.ImagePoster, 1100, "w1000"},
		{artworkkey.ImageBackdrop, 2688, "w2560"},
		{artworkkey.ImageBackdrop, 3011, "w2560"},
		{artworkkey.ImageBackdrop, 3012, artworkkey.OriginalVariant},
	} {
		if got := Variant(tc.imageType, Width(tc.px)); got != tc.want {
			t.Errorf("Variant(%q, Width(%d)) = %q, want %q", tc.imageType, tc.px, got, tc.want)
		}
	}
}
