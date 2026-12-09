package imagesize

import (
	"testing"

	"github.com/Silo-Server/silo-server/internal/artworkkey"
)

func TestProviderDownloadVariant(t *testing.T) {
	tests := []struct {
		imageType string
		want      string
	}{
		{artworkkey.ImageProfile, PluginVariantLarge},
		{artworkkey.ImageStill, PluginVariantFull},
		{artworkkey.ImageThumb, PluginVariantFull},
		{artworkkey.ImagePoster, PluginVariantOriginal},
		{artworkkey.ImageBackdrop, PluginVariantOriginal},
		{artworkkey.ImageLogo, PluginVariantOriginal},
		{artworkkey.ImageBanner, PluginVariantOriginal},
		{artworkkey.ImageClearArt, PluginVariantOriginal},
		{artworkkey.ImageDisc, PluginVariantOriginal},
		{"", PluginVariantOriginal},
	}
	for _, tt := range tests {
		if got := ProviderDownloadVariant(tt.imageType); got != tt.want {
			t.Errorf("ProviderDownloadVariant(%q) = %q, want %q", tt.imageType, got, tt.want)
		}
	}
}
