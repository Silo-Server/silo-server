package imagesize

import (
	"fmt"
	"strconv"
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

func TestVariantForWidthTolerance(t *testing.T) {
	for _, tc := range []struct {
		imageType string
		px        int
		want      string
	}{
		// Poster ladder: 1000, 500, 300.
		{artworkkey.ImagePoster, 300, "w300"},
		{artworkkey.ImagePoster, 320, "w300"},
		{artworkkey.ImagePoster, 352, "w300"},
		{artworkkey.ImagePoster, 353, "w500"},
		{artworkkey.ImagePoster, 500, "w500"},
		{artworkkey.ImagePoster, 540, "w500"},
		{artworkkey.ImagePoster, 588, "w500"},
		{artworkkey.ImagePoster, 589, "w1000"},
		{artworkkey.ImagePoster, 1080, "w1000"},
		{artworkkey.ImagePoster, 1176, "w1000"},
		{artworkkey.ImagePoster, 1177, artworkkey.OriginalVariant},

		// Profile/photo ladder: 500, 300.
		{artworkkey.ImageProfile, 320, "w300"},
		{artworkkey.ImageProfile, 520, "w500"},
		{artworkkey.ImageProfile, 588, "w500"},
		{artworkkey.ImageProfile, 589, artworkkey.OriginalVariant},

		// Still ladder: 1280, 500, 300.
		{artworkkey.ImageStill, 352, "w300"},
		{artworkkey.ImageStill, 540, "w500"},
		{artworkkey.ImageStill, 589, "w1280"},
		{artworkkey.ImageStill, 1440, "w1280"},
		{artworkkey.ImageStill, 1505, "w1280"},
		{artworkkey.ImageStill, 1506, artworkkey.OriginalVariant},

		// Backdrop ladder: 2560, 1920, 1280, 300.
		{artworkkey.ImageBackdrop, 352, "w300"},
		{artworkkey.ImageBackdrop, 1440, "w1280"},
		{artworkkey.ImageBackdrop, 2048, "w1920"},
		{artworkkey.ImageBackdrop, 2258, "w1920"},
		{artworkkey.ImageBackdrop, 2259, "w2560"},
		{artworkkey.ImageBackdrop, 2688, "w2560"},
		{artworkkey.ImageBackdrop, 3011, "w2560"},
		{artworkkey.ImageBackdrop, 3012, artworkkey.OriginalVariant},

		// Logo ladder: 1280, 500.
		{artworkkey.ImageLogo, 540, "w500"},
		{artworkkey.ImageLogo, 589, "w1280"},
		{artworkkey.ImageLogo, 1505, "w1280"},
		{artworkkey.ImageLogo, 1506, artworkkey.OriginalVariant},
	} {
		t.Run(fmt.Sprintf("%s/%d", tc.imageType, tc.px), func(t *testing.T) {
			if got := Variant(tc.imageType, Width(tc.px)); got != tc.want {
				t.Fatalf("Variant(%q, Width(%d)) = %q, want %q", tc.imageType, tc.px, got, tc.want)
			}
		})
	}
}

func TestPluginVariantForWidthTolerance(t *testing.T) {
	for _, tc := range []struct {
		px        int
		want      string
		wantPhoto string
	}{
		{320, PluginVariantCard, PluginVariantLarge},
		{352, PluginVariantCard, PluginVariantLarge},
		{353, PluginVariantFeatured, PluginVariantLarge},
		{540, PluginVariantFeatured, PluginVariantLarge},
		{588, PluginVariantFeatured, PluginVariantLarge},
		{589, PluginVariantLarge, PluginVariantLarge},
		{1505, PluginVariantLarge, PluginVariantLarge},
		{1506, PluginVariantOriginal, PluginVariantOriginal},
	} {
		t.Run(strconv.Itoa(tc.px), func(t *testing.T) {
			if got := PluginVariant(Width(tc.px)); got != tc.want {
				t.Errorf("PluginVariant(Width(%d)) = %q, want %q", tc.px, got, tc.want)
			}
			if got := PhotoPluginVariant(Width(tc.px)); got != tc.wantPhoto {
				t.Errorf("PhotoPluginVariant(Width(%d)) = %q, want %q", tc.px, got, tc.wantPhoto)
			}
		})
	}
}
